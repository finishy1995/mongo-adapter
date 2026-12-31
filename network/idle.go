package network

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/panjf2000/gnet/v2"
)

// Only connection lifecycle events and reconfiguration take the lock.
type idleLoop struct {
	mu       sync.Mutex
	clients  int
	loop     gnet.EventLoop
	override *time.Duration
	stop     chan struct{}
	traffic  atomic.Bool
}

func (w *idleLoop) open(loop gnet.EventLoop, interval time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.override != nil {
		interval = *w.override
	}
	w.clients++
	if w.clients == 1 {
		w.loop = loop
		w.restart(interval)
	}
}

func (w *idleLoop) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.clients--
	if w.clients == 0 {
		w.loop = nil
		w.restart(0)
	}
}

func (s *Server) SetIdleWake(interval time.Duration) {
	w := &s.waker
	w.mu.Lock()
	defer w.mu.Unlock()
	w.override = &interval
	w.restart(interval)
}

func (w *idleLoop) restart(interval time.Duration) {
	if w.stop != nil {
		close(w.stop)
		w.stop = nil
	}
	if w.clients > 0 && interval > 0 {
		w.stop = make(chan struct{})
		go w.run(w.loop, interval, w.stop)
	}
}

// One optional ticker per listener, regardless of the number of clients. Skip
// active intervals and allow at most one outstanding local wakeup. No data
// goes to the database or to any client.
func (w *idleLoop) run(loop gnet.EventLoop, interval time.Duration, stop <-chan struct{}) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	ack := make(chan struct{}, 1)
	wake := gnet.RunnableFunc(func(context.Context) error {
		ack <- struct{}{}
		return nil
	})
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if w.traffic.Swap(false) {
				continue
			}
			if loop.Execute(context.Background(), wake) != nil {
				return
			}
		}
		select {
		case <-stop:
			return
		case <-ack:
		}
	}
}
