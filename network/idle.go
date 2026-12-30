package network

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/panjf2000/gnet/v2"
)

// The single socket event loop owns the client count. Only the activity
// indicator is shared with the optional ticker.
type idleLoop struct {
	clients int
	stop    chan struct{}
	traffic atomic.Bool
}

func (w *idleLoop) open(loop gnet.EventLoop, interval time.Duration) {
	if interval <= 0 {
		return
	}
	w.clients++
	if w.clients == 1 {
		w.stop = make(chan struct{})
		go w.run(loop, interval, w.stop)
	}
}

func (w *idleLoop) close() {
	if w.stop == nil {
		return
	}
	w.clients--
	if w.clients == 0 {
		close(w.stop)
		w.stop = nil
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
