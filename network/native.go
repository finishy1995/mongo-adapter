package network

import (
	"container/list"
	"context"
	"encoding/binary"
	"sync"
	"time"

	"finishy1995/mongo-adapter/protocol"
	"finishy1995/mongo-adapter/routing"
)

// Raw replies and writer-only commands (such as listIndexes) keep the
// upstream's native cursor ID. A former forward writer cannot be assumed to
// own every such ID after cutover. Keep a bounded history across sockets.
type NativeCursors struct {
	mu     sync.Mutex
	ids    map[int64]*list.Element
	recent list.List
}

type nativeCursor struct {
	id      int64
	owner   uint64
	account string
}

func (r *Routes) remember(reply []byte, i int, account string) {
	n := r.Native
	if n == nil {
		return
	}
	owner := r.Backends[i].ID
	if len(reply) < protocol.HeaderSize+4 {
		return
	}
	var id int64
	if int32(binary.LittleEndian.Uint32(reply[12:])) == protocol.OP_REPLY && len(reply) >= 36 {
		id = int64(binary.LittleEndian.Uint64(reply[20:]))
	}
	if id == 0 {
		id, _ = protocol.ReplyDocument(reply, false).Lookup("cursor", "id").Int64OK()
	}
	if id == 0 {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ids == nil {
		n.ids = make(map[int64]*list.Element)
	}
	cur := nativeCursor{id, owner, account}
	if e := n.ids[id]; e != nil {
		e.Value = cur
		n.recent.MoveToFront(e)
		return
	}
	n.ids[id] = n.recent.PushFront(cur)
	if n.recent.Len() > 4096 {
		old := n.recent.Remove(n.recent.Back()).(nativeCursor)
		delete(n.ids, old.id)
	}
}

func (r *Routes) nativeOwner(id int64, account string) int {
	if n := r.Native; n != nil {
		n.mu.Lock()
		defer n.mu.Unlock()
		if e := n.ids[id]; e != nil {
			cur := e.Value.(nativeCursor)
			for i, b := range r.Backends {
				if b.ID == cur.owner && account == cur.account {
					return i
				}
			}
			return -1
		}
	}
	return r.Plan.Writer()
}

func (r *Routes) kill(ctx context.Context, server *protocol.Server, session *protocol.Session, socket *routedSocket, frame []byte, cmd protocol.RoutedCommand, start time.Time) protocol.Response {
	all := cmd.KillIDs
	cmd.KillIDs = nil
	byOwner := make(map[int][]int64)
	for _, id := range all {
		if routing.TargetID(id) {
			cmd.KillIDs = append(cmd.KillIDs, id)
		} else {
			i := r.nativeOwner(id, socket.accountID())
			if i < 0 {
				cmd.KillIDs = append(cmd.KillIDs, id)
				continue
			}
			byOwner[i] = append(byOwner[i], id)
		}
	}
	noReply := cmd.Op == protocol.OP_KILL_CURSORS
	var out []byte
	if len(cmd.KillIDs) > 0 {
		killCtx, cancel := context.WithTimeout(ctx, r.Timeout)
		doc := routing.Kill(killCtx, cmd, r.cursorOwner)
		cancel()
		if !noReply {
			out = cmd.ReadReply(doc, 0)
		}
	}
	for i, ids := range byOwner {
		if len(ids) == len(all) {
			return r.send(ctx, server, session, socket, i, frame, cmd.Name, start)
		}
		request := cmd.KillRequest(frame, ids)
		if request == nil {
			return protocol.Response{}
		}
		part := r.send(ctx, server, session, socket, i, request, cmd.Name, start)
		if !noReply {
			reply := part.PrimaryReply()
			if reply == nil || !protocol.AcceptedReply(reply) {
				return part
			}
			if out == nil {
				out = reply
			} else {
				out = protocol.MergeKills(reply, out)
			}
		}
	}
	session.SetContext(nil)
	return server.WireResponse(cmd.Name, start, out, noReply)
}
