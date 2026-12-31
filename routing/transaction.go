package routing

import (
	"container/list"
	"context"
	"errors"

	"finishy1995/mongo-adapter/protocol"
)

var ErrTransaction = errors.New("transaction is no longer active on this writer")

// Drivers can change sockets between any two statements. Remember just the
// latest transaction per session, including terminal commands for commit
// retries. An evicted or unknown continuation must never reach a new writer.
const maxTransactionSessions = 65536

type transactions struct {
	epoch    uint64
	ctx      context.Context
	cancel   context.CancelFunc
	sessions map[sessionKey]*list.Element
	recent   list.List
}

type sessionKey struct {
	uuid    [16]byte
	account string
}

type transaction struct {
	key   sessionKey
	id    protocol.TransactionID
	epoch uint64
}

// Interrupt under the admission lock, then wake socket workers outside it.
// A rollback reopens the old writer but never resurrects old transactions.
func (t *transactions) interrupt() context.CancelFunc {
	cancel := t.cancel
	t.ctx, t.cancel = nil, nil
	t.epoch++
	return cancel
}

func (t *transactions) accept(id protocol.TransactionID, first bool, account string) bool {
	key := sessionKey{id.Session, account}
	e := t.sessions[key]
	if e != nil {
		last := e.Value.(transaction)
		if first && id.Number <= last.id.Number || !first && (last.id != id || last.epoch != t.epoch) {
			return false
		}
		t.recent.MoveToFront(e)
		e.Value = transaction{key, id, t.epoch}
	} else {
		if !first {
			return false
		}
		if t.sessions == nil {
			t.sessions = make(map[sessionKey]*list.Element)
		}
		if t.recent.Len() == maxTransactionSessions {
			old := t.recent.Remove(t.recent.Back()).(transaction)
			delete(t.sessions, old.key)
		}
		t.sessions[key] = t.recent.PushFront(transaction{key, id, t.epoch})
	}
	if t.ctx == nil {
		t.ctx, t.cancel = context.WithCancel(context.Background())
	}
	return true
}

// AdmitTransaction holds a first statement like any write. A continuation
// cannot wait through a cutover. Check it and pin its writer atomically.
func (p *Plan) AdmitTransaction(ctx context.Context, id protocol.TransactionID, first bool, account string) (int, context.Context, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !first && p.resume != nil {
		return 0, nil, ErrTransaction
	}
	if err := p.waitLocked(ctx); err != nil {
		return 0, nil, err
	}
	if !p.txns.accept(id, first, account) {
		return 0, nil, ErrTransaction
	}
	return p.admitLocked(), p.txns.ctx, nil
}

// FinishTransaction decides whether the reply belongs to a still-valid
// transaction at the same instant that the command leaves the drain count.
func (p *Plan) FinishTransaction(epoch context.Context, confirmed bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.doneLocked(confirmed)
	return p.txns.ctx == epoch
}
