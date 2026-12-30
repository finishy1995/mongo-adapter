package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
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

	cmd, noReply, err := decodeCommand(header.OpCode, buf[HeaderSize:])
	if err != nil {
		log.Errorf("Invalid request %d: %v", header.RequestID, err)
		return false
	}
	event.Command = cmd[0].Key
	log.Debugf("Request %d, opcode %d, command %s", header.RequestID, header.OpCode, event.Command)
	result := messageHandle(cmd)
	sent := noReply || s.sendResponse(conn, header.RequestID, header.OpCode, result)
	if len(s.hooks) != 0 {
		event.Success = sent && commandSucceeded(result)
	}
	return sent
}

func decodeCommand(op int32, body []byte) (bson.D, bool, error) {
	buf := bytes.NewBuffer(body)
	var flags uint32
	if err := binary.Read(buf, binary.LittleEndian, &flags); err != nil {
		return nil, false, err
	}

	var database string
	var noReply bool
	switch op {
	case OP_QUERY:
		namespace, err := readCString(buf)
		if err != nil {
			return nil, false, err
		}
		var ok bool
		database, ok = strings.CutSuffix(namespace, ".$cmd")
		if !ok || database == "" {
			return nil, false, errors.New("expected a command namespace")
		}
		// numberToSkip and numberToReturn are unused for command replies.
		if len(buf.Next(8)) != 8 {
			return nil, false, io.ErrUnexpectedEOF
		}
	case OP_MSG:
		// Only moreToCome is supported among the low 16 required bits.
		const moreToCome = 1 << 1
		if flags&0xffff&^moreToCome != 0 {
			return nil, false, fmt.Errorf("unsupported OP_MSG flags %#x", flags)
		}
		noReply = flags&moreToCome != 0
		if kind, err := buf.ReadByte(); err != nil || kind != 0 {
			return nil, false, errors.New("expected a kind 0 section")
		}
	default:
		return nil, false, fmt.Errorf("unsupported opcode %d", op)
	}

	raw, err := readBSONBytes(buf)
	if err != nil {
		return nil, false, err
	}
	if op == OP_QUERY && buf.Len() > 0 {
		// The optional projection is a second document, not part of the command.
		selector, err := readBSONBytes(buf)
		if err != nil || selector.Validate() != nil {
			return nil, false, errors.New("invalid return fields selector")
		}
	}
	if buf.Len() != 0 {
		return nil, false, errors.New("unexpected data after command")
	}
	var command bson.D
	if err := bson.Unmarshal(raw, &command); err != nil || len(command) == 0 {
		return nil, false, errors.New("invalid or empty BSON command")
	}
	if op == OP_QUERY {
		if _, ok := getValueFromD(command, "$db"); !ok {
			command = append(command, bson.E{Key: "$db", Value: database})
		}
	}
	return command, noReply, nil
}

func (s *Server) sendResponse(conn Conn, requestID int32, requestOpCode int32, doc bson.M) bool {
	response, err := bson.Marshal(doc)
	if err != nil {
		log.Errorf("Error marshaling response: %v", err)
		return false
	}

	header := MsgHeader{RequestID: requestID, ResponseTo: requestID, OpCode: OP_MSG}
	// OP_MSG has four zero flag bytes and one kind 0 byte.
	prefix := make([]byte, 5)
	if requestOpCode == OP_QUERY {
		header.OpCode = OP_REPLY
		prefix = make([]byte, 20)
		binary.LittleEndian.PutUint32(prefix[16:], 1) // numberReturned
	}
	header.MessageLength = int32(HeaderSize + len(prefix) + len(response))
	buf := bytes.NewBuffer(make([]byte, 0, header.MessageLength))
	binary.Write(buf, binary.LittleEndian, header)
	buf.Write(prefix)
	buf.Write(response)
	n, err := conn.Write(buf.Bytes())
	if err != nil || n != buf.Len() {
		log.Errorf("Error writing reply %d: %v, wrote %d/%d bytes", requestID, err, n, buf.Len())
		return false
	}
	return true
}
