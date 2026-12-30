package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"

	"go.mongodb.org/mongo-driver/bson"
)

// NoReply identifies frames that require no client acknowledgement.
// The envelope parser still validates the entire command before dispatch.
func NoReply(frame []byte) bool {
	if len(frame) < HeaderSize+4 {
		return false
	}
	switch int32(binary.LittleEndian.Uint32(frame[12:])) {
	case OP_INSERT, OP_UPDATE, OP_DELETE:
		return true
	case OP_MSG:
		return frame[HeaderSize]&2 != 0
	}
	return false
}

type request struct {
	doc          bson.D
	noReply      bool
	legacyCursor bool // OP_REPLY carries individual documents, not a command result.
	exhaust      bool
}

// A command envelope borrows the input until the driver call completes.
// Legacy opcodes already have their equivalent command in request.doc.
type envelope struct {
	request
	body      bson.Raw
	database  string
	sequences bson.D
}

func decodeCommand(op int32, body []byte) (request, error) {
	e, err := readEnvelope(op, body)
	if err != nil {
		return request{}, err
	}
	return e.decode()
}

// Mirror inspection, handshake and legacy compatibility need typed fields.
func (e envelope) decode() (request, error) {
	if e.body == nil {
		return e.request, nil
	}
	var doc bson.D
	if err := bson.Unmarshal(e.body, &doc); err != nil || len(doc) == 0 {
		return request{}, errors.New("invalid or empty BSON command")
	}
	if e.database != "" {
		if _, ok := getValueFromD(doc, "$db"); !ok {
			doc = append(doc, bson.E{Key: "$db", Value: e.database})
		}
	}
	for _, seq := range e.sequences {
		_, exists := getValueFromD(doc, seq.Key)
		if exists || sequenceCommand[seq.Key] != doc[0].Key {
			return request{}, errors.New("conflicting document sequence")
		}
	}
	e.doc = append(doc, e.sequences...)
	return e.request, nil
}

func readEnvelope(op int32, body []byte) (envelope, error) {
	var e envelope
	if len(body) < 4 {
		return e, io.ErrUnexpectedEOF
	}
	flags := binary.LittleEndian.Uint32(body)
	buf := bytes.NewBuffer(body[4:])
	switch op {
	case OP_MSG:
		const moreToCome = 1 << 1
		if flags&0xffff&^moreToCome != 0 {
			return e, fmt.Errorf("unsupported OP_MSG flags %#x", flags)
		}
		e.noReply = flags&moreToCome != 0
		err := e.readSections(buf)
		return e, err
	case OP_QUERY, OP_GET_MORE, OP_INSERT, OP_UPDATE, OP_DELETE:
		namespace, err := readCString(buf)
		if err != nil {
			return e, err
		}
		database, ok := strings.CutSuffix(namespace, ".$cmd")
		if op != OP_QUERY || !ok {
			e.request, err = legacyRequest(op, flags, namespace, buf)
			return e, err
		}
		if database == "" {
			return e, errors.New("missing database")
		}
		// numberToSkip and numberToReturn are unused for command replies.
		if len(buf.Next(8)) != 8 {
			return e, io.ErrUnexpectedEOF
		}
		e.database = database
		e.body, err = readBSON(buf, maxCommandSize)
		if err != nil {
			return e, err
		}
		if buf.Len() > 0 {
			selector, err := readBSONBytes(buf)
			if err != nil || selector.Validate() != nil || buf.Len() != 0 {
				return e, errors.New("invalid return fields selector")
			}
		}
		return e, nil
	default:
		return e, fmt.Errorf("unsupported opcode %d", op)
	}
}

// A body and its sequences may arrive in either order.
func (e *envelope) readSections(buf *bytes.Buffer) error {
	for buf.Len() > 0 {
		kind, _ := buf.ReadByte()
		switch kind {
		case 0:
			if e.body != nil {
				return errors.New("duplicate OP_MSG body")
			}
			var err error
			e.body, err = readBSON(buf, maxCommandSize)
			if err != nil {
				return err
			}
		case 1:
			seq, err := readSequence(buf)
			if err != nil {
				return err
			}
			if _, exists := getValueFromD(e.sequences, seq.Key); exists {
				return errors.New("duplicate sequence")
			}
			e.sequences = append(e.sequences, seq)
		default:
			return fmt.Errorf("unknown OP_MSG section %d", kind)
		}
	}
	if e.body == nil {
		return errors.New("missing OP_MSG body")
	}
	return nil
}

var sequenceCommand = map[string]string{
	"documents": "insert", "updates": "update", "deletes": "delete",
	"ops": "bulkWrite", "nsInfo": "bulkWrite",
}

func readSequence(buf *bytes.Buffer) (bson.E, error) {
	if buf.Len() < 4 {
		return bson.E{}, io.ErrUnexpectedEOF
	}
	// Size includes its own four bytes, but excludes the kind byte.
	n := int(binary.LittleEndian.Uint32(buf.Bytes()))
	if n < 5 || n > buf.Len() {
		return bson.E{}, errors.New("invalid document sequence length")
	}
	section := bytes.NewBuffer(buf.Next(n)[4:])
	key, err := readCString(section)
	if err != nil || sequenceCommand[key] == "" {
		return bson.E{}, errors.New("invalid document sequence identifier")
	}
	docs, err := readDocuments(section)
	return bson.E{Key: key, Value: docs}, err
}

func readDocuments(buf *bytes.Buffer) ([]bson.Raw, error) {
	docs := make([]bson.Raw, 0)
	for buf.Len() > 0 {
		raw, err := readBSONBytes(buf)
		if err != nil || raw.Validate() != nil || len(docs) >= 100_000 {
			return nil, errors.New("invalid write batch")
		}
		docs = append(docs, raw)
	}
	return docs, nil
}
