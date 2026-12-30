package protocol

import (
	"encoding/binary"
	"io"
	"time"

	"finishy1995/mongo-adapter/library/log"

	"go.mongodb.org/mongo-driver/bson"
)

type Conn interface {
	io.Reader
	io.Writer
}

type Server struct {
	hooks []Hook
}

func NewServer(hooks ...Hook) *Server {
	return &Server{hooks: hooks}
}

// OnMessage handles exactly one frame. A false result closes this connection.
func (s *Server) OnMessage(conn Conn, buf []byte) bool {
	var event RequestEvent
	if len(s.hooks) > 0 {
		start := time.Now()
		defer func() {
			event.Duration = time.Since(start)
			for _, hook := range s.hooks {
				runHook(hook, event)
			}
		}()
	}
	var header MsgHeader
	if _, err := binary.Decode(buf, binary.LittleEndian, &header); err != nil ||
		int(header.MessageLength) != len(buf) || len(buf) > MaxMessageSize {
		log.Errorf("Invalid frame length: %d", len(buf))
		return false
	}

	req, err := decodeCommand(header.OpCode, buf[HeaderSize:])
	if err != nil {
		log.Errorf("Invalid request %d: %v", header.RequestID, err)
		return false
	}
	event.Command = req.doc[0].Key
	log.Debugf("Request %d, opcode %d, command %s", header.RequestID, header.OpCode, event.Command)
	result := forward(conn, header.OpCode, req.doc)
	sent := req.noReply
	if req.legacyCursor {
		sent = sendCursorReply(conn, header.RequestID, req, result)
	} else if !req.noReply {
		sent = s.sendResponse(conn, header.RequestID, header.OpCode, result)
	}
	if len(s.hooks) != 0 {
		event.Success = sent && commandSucceeded(result)
	}
	return sent
}

func (s *Server) sendResponse(conn Conn, requestID int32, requestOpCode int32, response bson.Raw) bool {
	if len(response) == 0 {
		return false
	}

	if requestOpCode == OP_QUERY {
		return writeReply(conn, requestID, OpReply{}, []bson.Raw{response})
	}
	// OP_MSG has four zero flag bytes and one kind 0 byte.
	frame := make([]byte, HeaderSize+5, HeaderSize+5+len(response))
	return writeFrame(conn, requestID, OP_MSG, append(frame, response...))
}

func writeReply(conn Conn, requestID int32, reply OpReply, docs []bson.Raw) bool {
	reply.NumberReturned = int32(len(docs))
	size := HeaderSize + 20
	for _, doc := range docs {
		size += len(doc)
	}
	frame := make([]byte, HeaderSize+20, size)
	binary.Encode(frame[HeaderSize:], binary.LittleEndian, reply)
	for _, doc := range docs {
		frame = append(frame, doc...)
	}
	return writeFrame(conn, requestID, OP_REPLY, frame)
}

func writeFrame(conn Conn, requestID, op int32, frame []byte) bool {
	header := MsgHeader{MessageLength: int32(len(frame)), RequestID: requestID, ResponseTo: requestID, OpCode: op}
	binary.Encode(frame, binary.LittleEndian, header)
	n, err := conn.Write(frame)
	if err != nil || n != len(frame) {
		log.Errorf("Error writing reply %d: %v, wrote %d/%d bytes", requestID, err, n, len(frame))
		return false
	}
	return true
}
