package mirror

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"time"

	"finishy1995/mongo-adapter/protocol"

	bolt "go.etcd.io/bbolt"
	"go.mongodb.org/mongo-driver/bson"
)

// All durable state belongs to one mounted directory. bbolt provides exclusive
// ownership, atomic commits and fsync. Never turn on NoSync or use a temporary
// fallback when the configured volume is missing or unwritable.
type oplog struct {
	db *bolt.DB
	// Immutable after startup. Nonzero only AFTER the window-wide
	// dispatch reservation has been synchronously committed.
	dispatchFrom uint64
}

var (
	metaBucket    = []byte("meta")
	requestBucket = []byte("requests")
	replyBucket   = []byte("replies")
	scanBucket    = []byte("cursors")
	identityKey   = []byte("identity-v1")
	checkpointKey = []byte("checkpoint")
	dispatchKey   = []byte("dispatch")
	windowKey     = []byte("dispatch-window-v1")
	captureKey    = []byte("async-capture-open")
	stopKey       = []byte("resync-required")
	errRecord     = errors.New("invalid mirror oplog record")
)

func idKey(id uint64) []byte { return binary.BigEndian.AppendUint64(nil, id) }

func checked(data []byte) []byte {
	return binary.LittleEndian.AppendUint32(data, crc32.ChecksumIEEE(data))
}

func unpack(data []byte) ([]byte, error) {
	n := len(data) - 4
	if n < 0 || crc32.ChecksumIEEE(data[:n]) != binary.LittleEndian.Uint32(data[n:]) {
		return nil, errRecord
	}
	return data[:n], nil
}

func openOplog(dir, primary, target string) (*oplog, error) {
	if dir == "" {
		return nil, errors.New("missing mirror oplog directory")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "oplog.db")
	if info, err := os.Lstat(path); err == nil && (!info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() == 0) {
		return nil, errors.New("mirror oplog must be a nonempty private regular file")
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: 250 * time.Millisecond})
	if err != nil {
		return nil, fmt.Errorf("open mirror oplog: %w", err)
	}
	identity := sha256.Sum256([]byte(primary + "\x00" + target))
	err = db.Update(func(tx *bolt.Tx) error {
		m := tx.Bucket(metaBucket)
		if m != nil {
			if !bytes.Equal(m.Get(identityKey), identity[:]) {
				return errors.New("mirror oplog belongs to another source, target or format")
			}
			if tx.Bucket(requestBucket) == nil || tx.Bucket(replyBucket) == nil || tx.Bucket(scanBucket) == nil {
				return errRecord
			}
			return nil
		}
		if name, _ := tx.Cursor().First(); name != nil {
			return errRecord
		}
		for _, name := range [][]byte{metaBucket, requestBucket, replyBucket, scanBucket} {
			if _, err := tx.CreateBucket(name); err != nil {
				return err
			}
		}
		m = tx.Bucket(metaBucket)
		if err := m.Put(identityKey, identity[:]); err != nil {
			return err
		}
		return m.Put(checkpointKey, idKey(0))
	})
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return &oplog{db: db}, nil
}

// Reserve the verification window before accepting traffic. A crash can
// leave no trace of a forwarded request, even when seq == checkpoint.
func (l *oplog) beginCapture(v *Verifier) error {
	first := v.checkpoint.Load() + 1
	if first == 0 {
		return errRecord
	}
	err := l.db.Update(func(tx *bolt.Tx) error {
		m := tx.Bucket(metaBucket)
		if m.Get(captureKey) != nil || m.Get(windowKey) != nil {
			v.stopped.Store(&stop{seq: v.sequence.Load() + 1, reason: "unclean_shutdown"})
			return nil
		}
		// Reserve [first, MaxUint64] before any target mutation, including
		// replay of previously committed records. A crash anywhere in this
		// interval makes automatic replay unsafe, even with an empty log.
		if err := m.Put(windowKey, checked(append(idKey(first), idKey(^uint64(0))...))); err != nil {
			return err
		}
		return m.Put(captureKey, []byte{1})
	})
	if err == nil && !v.halted() {
		l.dispatchFrom = first
	}
	return err
}

func (l *oplog) covers(seq uint64) bool {
	return l.dispatchFrom != 0 && seq >= l.dispatchFrom
}

// Called only after listener, replay and all journal workers have stopped.
// Never disarm the durable fence when progress is ahead of the checkpoint.
func (l *oplog) endCapture(applied uint64) error {
	return l.db.Update(func(tx *bolt.Tx) error {
		m := tx.Bucket(metaBucket)
		reservation, err := unpack(m.Get(windowKey))
		if err != nil || l.dispatchFrom == 0 || !bytes.Equal(reservation, append(idKey(l.dispatchFrom), idKey(^uint64(0))...)) ||
			!bytes.Equal(m.Get(checkpointKey), idKey(applied)) || m.Get(captureKey) == nil || m.Get(stopKey) != nil || m.Get(dispatchKey) != nil {
			return errRecord
		}
		if err := m.Delete(windowKey); err != nil {
			return err
		}
		return m.Delete(captureKey)
	})
}

// Records own immutable wire data. The relay never waits for their commit.
type record struct {
	seq   uint64
	data  []byte // journal value with space for the CRC outside the wire view
	reply bool
	after func()
}

const replyMetadataSize = 9 // arrival time (8) and overlap flag (1)

// Own the gnet input once. The relay sees just the immutable wire bytes,
// while the writer can append the checksum without copying a large frame.
func newRecord(seq uint64, frame []byte, reply bool, after func()) record {
	size := len(frame)
	if reply {
		size += replyMetadataSize
	}
	e := record{seq: seq, data: make([]byte, size, size+4), reply: reply, after: after}
	copy(e.wire(), frame)
	if reply {
		binary.LittleEndian.PutUint64(e.data, uint64(time.Now().UnixNano()))
	}
	return e
}

func (e record) wire() []byte {
	offset := 0
	if e.reply {
		offset = replyMetadataSize
	}
	return e.data[offset:len(e.data):len(e.data)]
}

func (l *oplog) append(batch ...record) error {
	return l.commit(batch, progress{})
}

// Only the background journal writer calls commit during normal operation.
// Save responses and any already verified prefix in one atomic transaction.
func (l *oplog) commit(batch []record, p progress) error {
	return l.db.Update(func(tx *bolt.Tx) error {
		req := tx.Bucket(requestBucket)
		var replies *bolt.Bucket
		for _, e := range batch {
			key := idKey(e.seq)
			bucket := req
			if !e.reply {
				n, err := req.NextSequence()
				if err != nil {
					return err
				}
				if n != e.seq {
					return errRecord
				}
			} else {
				if replies == nil {
					replies = tx.Bucket(replyBucket)
				}
				if req.Get(key) == nil || replies.Get(key) != nil {
					return errRecord
				}
				bucket = replies
			}
			if err := bucket.Put(key, checked(e.data)); err != nil {
				return err
			}
		}
		if p.last != 0 {
			return completeRange(tx, p.first, p.last, p.changes)
		}
		return nil
	})
}

func (l *oplog) restore(v *Verifier) error {
	return l.db.View(func(tx *bolt.Tx) error {
		m := tx.Bucket(metaBucket)
		requests := tx.Bucket(requestBucket)
		replies := tx.Bucket(replyBucket)
		if len(m.Get(checkpointKey)) != 8 {
			return errRecord
		}
		last := binary.BigEndian.Uint64(m.Get(checkpointKey))
		v.checkpoint.Store(last)
		v.applied.Store(last)
		v.sequence.Store(requests.Sequence())
		if marker := m.Get(stopKey); marker != nil {
			data, err := unpack(marker)
			if err != nil || len(data) <= 8 {
				return errRecord
			}
			v.stopped.Store(&stop{seq: binary.BigEndian.Uint64(data), reason: string(data[8:])})
		} else if m.Get(dispatchKey) != nil {
			v.stopped.Store(&stop{seq: last + 1, reason: "unconfirmed_target_write"})
		}
		err := requests.ForEach(func(k, data []byte) error {
			if len(k) != 8 || binary.BigEndian.Uint64(k) != last+1 {
				return errRecord
			}
			last++
			request, err := unpack(data)
			if err != nil {
				return err
			}
			name, valid := protocol.CommandName(request)
			read, supported := protocol.MirrorRead(name)
			if !valid || !supported {
				return errRecord
			}
			reply := replies.Get(k)
			if reply == nil {
				// An unanswered read no longer has a client. A write (or
				// possible $out) might have committed. Never guess its fate.
				if (!read || name == "aggregate") && !v.halted() {
					v.stopped.Store(&stop{seq: last, reason: "unconfirmed_primary_write"})
				}
			} else {
				raw, err := unpack(reply)
				if err != nil || len(raw) < replyMetadataSize {
					return errRecord
				}
				v.bytes.Add(int64(len(raw) - replyMetadataSize))
				if !read {
					v.latency.observe(last, raw)
				}
			}
			v.pending.Add(1)
			v.bytes.Add(int64(len(request)))
			return nil
		})
		if err != nil || last != requests.Sequence() {
			return errRecord
		}
		v.restored = last
		return tx.Bucket(scanBucket).ForEach(func(_, data []byte) error {
			p, err := unpack(data)
			if err != nil {
				return err
			}
			var saved savedScan
			if bson.Unmarshal(p, &saved) != nil || saved.ID == 0 || saved.Bytes <= 0 {
				return errRecord
			}
			key := cursorKey{db: saved.DB, collection: saved.Collection, id: saved.ID}
			v.scans[key] = &scan{query: saved.Query, docs: saved.Docs, bytes: saved.Bytes, updated: saved.Updated, overlap: saved.Overlap}
			v.bytes.Add(int64(saved.Bytes))
			return nil
		})
	})
}

// Peek only the oldest admitted ID. A later response can never overtake an
// earlier request, even if their acknowledgements arrive in reverse order.
func (l *oplog) head(restored uint64) (*operation, error) {
	return l.next(0, restored)
}

// Read only the next contiguous record. Never hold a bbolt read transaction
// across a driver call, and never skip a missing reply to fill a batch.
func (l *oplog) next(want, restored uint64) (*operation, error) {
	var op *operation
	err := l.db.View(func(tx *bolt.Tx) error {
		requests := tx.Bucket(requestBucket)
		seq := want
		if seq == 0 {
			last := tx.Bucket(metaBucket).Get(checkpointKey)
			if len(last) != 8 {
				return errRecord
			}
			seq = binary.BigEndian.Uint64(last) + 1
		}
		if seq > requests.Sequence() {
			return nil
		}
		k := idKey(seq)
		data := requests.Get(k)
		if data == nil {
			return errRecord
		}
		reply := tx.Bucket(replyBucket).Get(k)
		if reply == nil && seq > restored {
			return nil
		}
		request, err := unpack(data)
		if err != nil || len(request) < protocol.HeaderSize {
			return errRecord
		}
		name, _ := protocol.CommandName(request)
		op = &operation{seq: seq, id: int32(binary.LittleEndian.Uint32(request[4:])), name: name, request: bytes.Clone(request)}
		if reply != nil {
			raw, err := unpack(reply)
			if err != nil || len(raw) < replyMetadataSize {
				return errRecord
			}
			op.ready = time.Unix(0, int64(binary.LittleEndian.Uint64(raw)))
			op.overlap = raw[8] != 0
			op.reply = bytes.Clone(raw[replyMetadataSize:])
		}
		return nil
	})
	return op, err
}

func (l *oplog) mark(key, value []byte) error {
	return l.db.Update(func(tx *bolt.Tx) error {
		m := tx.Bucket(metaBucket)
		if value == nil {
			return m.Delete(key)
		}
		return m.Put(key, value)
	})
}

type savedScan struct {
	DB, Collection string
	ID             int64
	Query          protocol.MirrorCommand
	Docs           []bson.Raw
	Bytes          int
	Updated        time.Time
	Overlap        bool
}

// Commit cursor changes, completion and reclamation in the same transaction.
// A crash either preserves the old batch and its input, or the new checkpoint.
func (l *oplog) complete(seq uint64, changes map[cursorKey]*scan) error {
	return l.commit(nil, progress{first: seq, last: seq, changes: changes})
}

func completeRange(tx *bolt.Tx, first, last uint64, changes map[cursorKey]*scan) error {
	m := tx.Bucket(metaBucket)
	if first > last || !bytes.Equal(m.Get(checkpointKey), idKey(first-1)) {
		return errRecord
	}
	for key, s := range changes {
		scans := tx.Bucket(scanBucket)
		id := append(idKey(uint64(key.id)), key.db+"\x00"+key.collection...)
		if s == nil {
			if err := scans.Delete(id); err != nil {
				return err
			}
			continue
		}
		p, err := bson.Marshal(savedScan{key.db, key.collection, key.id, s.query, s.docs, s.bytes, s.updated, s.overlap})
		if err != nil {
			return err
		}
		if err := scans.Put(id, checked(p)); err != nil {
			return err
		}
	}
	requests, replies := tx.Bucket(requestBucket), tx.Bucket(replyBucket)
	for seq := first; ; seq++ {
		k := idKey(seq)
		if requests.Get(k) == nil {
			return errRecord
		}
		if err := requests.Delete(k); err != nil {
			return err
		}
		if err := replies.Delete(k); err != nil {
			return err
		}
		if seq == last {
			break
		}
	}
	// Neither a partial nor a full checkpoint may clear the window
	// reservation. Only endCapture can release the dispatch fence.
	return m.Put(checkpointKey, idKey(last))
}
