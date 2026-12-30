package mirror

import (
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/protocol"

	bolt "go.etcd.io/bbolt"
)

var riskBucket = []byte("compatibility-v1")

const (
	maxCheckBytes = 8 << 20
	maxFindings   = 4096
	checkBatch    = 128
)

// Findings are advisory and independent of the ordered write journal. Only
// aggregate counts and names are stored, never a query, value or client ID.
type Finding struct {
	Rule       string    `json:"rule"`
	Version    string    `json:"changed_in"`
	Command    string    `json:"command"`
	Database   string    `json:"database"`
	Collection string    `json:"collection"`
	Count      uint64    `json:"count"`
	First      time.Time `json:"first_seen"`
	Last       time.Time `json:"last_seen"`
}

func (f Finding) key() string {
	return f.Rule + "\x00" + f.Command + "\x00" + f.Database + "\x00" + f.Collection
}

type CheckStats struct {
	Scanned     int64  `json:"scanned"`
	Skipped     int64  `json:"skipped"`
	Dropped     int64  `json:"dropped"`
	Hits        uint64 `json:"hits"`
	Findings    int64  `json:"findings"`
	Unflushed   int64  `json:"unflushed"`
	FlushErrors int64  `json:"flush_errors"`
}

type checkJob struct {
	frame []byte
	// Selected target reads share their already validated BSON.
	db, collection, command string
	at                      time.Time
	source, target          int32
}

type checker struct {
	logLabel                                                          string
	db                                                                *bolt.DB
	queue                                                             chan checkJob
	sourceWire, targetWire                                            atomic.Int32
	bytes, scanned, skipped, dropped, unflushed, flushErrors, entries atomic.Int64
	hits                                                              atomic.Uint64

	mu    sync.RWMutex
	cache map[string]Finding
	// Only the background worker touches dirty. Save absolute counts so
	// retrying a failed bbolt transaction never counts a request twice.
	dirty map[string]Finding
}

func (c *checker) open(db *bolt.DB) error {
	c.db = db
	c.queue = make(chan checkJob, 1024)
	c.cache = make(map[string]Finding)
	c.dirty = make(map[string]Finding)
	return db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(riskBucket)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, p []byte) error {
			data, err := unpack(p)
			var f Finding
			if err != nil || json.Unmarshal(data, &f) != nil || f.key() != string(k) || f.Count == 0 || len(c.cache) >= maxFindings {
				return errors.New("invalid compatibility findings in mirror oplog")
			}
			c.cache[string(k)] = f
			c.entries.Add(1)
			c.hits.Add(f.Count)
			return nil
		})
	})
}

// The producer never blocks. Input must be immutable owned memory.
func (c *checker) submit(job checkJob) {
	if c.queue == nil {
		return
	}
	switch job.command {
	case "find", "aggregate", "count", "distinct", "update", "delete", "findAndModify", "findandmodify":
	default:
		return
	}
	n := int64(len(job.frame))
	if c.bytes.Add(n) <= maxCheckBytes {
		job.at = time.Now().UTC()
		job.source, job.target = c.sourceWire.Load(), c.targetWire.Load()
		select {
		case c.queue <- job:
			return
		default:
		}
	}
	c.bytes.Add(-n)
	c.dropped.Add(1)
}

func (c *checker) run() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case job, ok := <-c.queue:
			if !ok {
				c.flush()
				return
			}
			before := c.unflushed.Load()
			c.inspect(job)
			c.bytes.Add(-int64(len(job.frame)))
			if before < checkBatch && c.unflushed.Load() >= checkBatch {
				c.flush()
			}
		case <-ticker.C:
			c.flush()
		}
	}
}

func (c *checker) inspect(job checkJob) {
	var cmd protocol.RoutedCommand
	if job.db != "" {
		cmd.Name, cmd.Database, cmd.Collection, cmd.BSON, cmd.Read = job.command, job.db, job.collection, job.frame, true
	} else {
		var ok bool
		cmd, ok = protocol.InspectCommand(job.frame)
		if !ok {
			c.skipped.Add(1)
			return
		}
	}
	if len(cmd.Database)+len(cmd.Collection) > 512 || !utf8.ValidString(cmd.Database) || !utf8.ValidString(cmd.Collection) {
		c.skipped.Add(1)
		return
	}
	for _, rule := range compatibilityRules {
		if rule.crosses(job.source, job.target) && rule.matches(cmd) {
			c.record(Finding{Rule: rule.id, Version: rule.version, Command: cmd.Name, Database: cmd.Database,
				Collection: cmd.Collection, First: job.at, Last: job.at})
		}
	}
	c.scanned.Add(1)
}

func (c *checker) record(f Finding) {
	key := f.key()
	c.mu.Lock()
	prev, found := c.cache[key]
	if found {
		f.First = prev.First
	} else if len(c.cache) >= maxFindings {
		c.mu.Unlock()
		c.dropped.Add(1)
		return
	}
	f.Count = prev.Count + 1
	c.cache[key] = f
	c.mu.Unlock()
	if c.db != nil {
		c.dirty[key] = f
		c.unflushed.Add(1)
	}
	c.hits.Add(1)
	if !found {
		c.entries.Add(1)
		log.Warnf("[COMPAT]%s rule=%s changed_in=%s command=%s see=/compatibility", c.logLabel, f.Rule, f.Version, f.Command)
	}
}

func (c *checker) flush() {
	if len(c.dirty) == 0 {
		return
	}
	err := c.db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(riskBucket)
		if err != nil {
			return err
		}
		for k, f := range c.dirty {
			data, err := json.Marshal(f)
			if err != nil {
				return err
			}
			if err := b.Put([]byte(k), checked(data)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		c.flushErrors.Add(1)
		log.Errorf("[COMPAT]%s failed to persist findings, pending=%d", c.logLabel, c.unflushed.Load())
		return
	}
	clear(c.dirty)
	c.unflushed.Store(0)
}

func (c *checker) stats() CheckStats {
	return CheckStats{Scanned: c.scanned.Load(), Skipped: c.skipped.Load(), Dropped: c.dropped.Load(),
		Hits: c.hits.Load(), Findings: c.entries.Load(), Unflushed: c.unflushed.Load(), FlushErrors: c.flushErrors.Load()}
}

func (v *Verifier) Findings() []Finding {
	return v.checker.findings()
}

func (c *checker) findings() []Finding {
	c.mu.RLock()
	out := make([]Finding, 0, len(c.cache))
	for _, f := range c.cache {
		out = append(out, f)
	}
	c.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].key() < out[j].key()
	})
	return out
}

// Learn the source generation from application handshakes without probes.
func (v *Verifier) ObserveHello(frame []byte) {
	if n, ok := protocol.ReplyDocument(frame, false).Lookup("maxWireVersion").AsInt64OK(); ok && n > 0 && n < 1024 {
		v.checker.sourceWire.Store(int32(n))
	}
}
