package mirror

import (
	"bytes"
	"sync"
)

// Observer runs the advisory checker without a verifier, journal or database
// connection. Unknown version boundaries are checked conservatively.
type Observer struct {
	c      checker
	worker sync.WaitGroup
}

func NewObserver() *Observer {
	o := &Observer{}
	o.c.queue = make(chan checkJob, 1024)
	o.c.cache = make(map[string]Finding)
	o.worker.Go(o.c.run)
	return o
}

func (o *Observer) Observe(name string, frame []byte) {
	switch name {
	case "find", "aggregate", "count", "distinct", "update", "delete", "findAndModify", "findandmodify":
		if len(frame) > maxCheckBytes {
			o.c.dropped.Add(1)
			return
		}
		o.c.submit(checkJob{command: name, frame: bytes.Clone(frame)})
	}
}

func (o *Observer) Findings() []Finding { return o.c.findings() }
func (o *Observer) Close()              { close(o.c.queue); o.worker.Wait() }
