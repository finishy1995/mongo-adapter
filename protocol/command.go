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

type request struct {
	doc          bson.D
	noReply      bool
	legacyCursor bool // OP_REPLY carries individual documents, not a command result.
	exhaust      bool
}

func decodeCommand(op int32, body []byte) (request, error) {
	buf := bytes.NewBuffer(body)
	var flags uint32
	if err := binary.Read(buf, binary.LittleEndian, &flags); err != nil {
		return request{}, err
	}
	switch op {
	case OP_MSG:
		const moreToCome = 1 << 1
		if flags&0xffff&^moreToCome != 0 {
			return request{}, fmt.Errorf("unsupported OP_MSG flags %#x", flags)
		}
		doc, err := readSections(buf)
		return request{doc: doc, noReply: flags&moreToCome != 0}, err
	case OP_QUERY, OP_GET_MORE, OP_INSERT, OP_UPDATE, OP_DELETE:
		namespace, err := readCString(buf)
		if err != nil {
			return request{}, err
		}
		database, ok := strings.CutSuffix(namespace, ".$cmd")
		if op != OP_QUERY || !ok {
			return legacyRequest(op, flags, namespace, buf)
		}
		if database == "" {
			return request{}, errors.New("missing database")
		}
		// numberToSkip and numberToReturn are unused for command replies.
		if len(buf.Next(8)) != 8 {
			return request{}, io.ErrUnexpectedEOF
		}
		doc, err := readCommand(buf)
		if err != nil {
			return request{}, err
		}
		if buf.Len() > 0 {
			selector, err := readBSONBytes(buf)
			if err != nil || selector.Validate() != nil || buf.Len() != 0 {
				return request{}, errors.New("invalid return fields selector")
			}
		}
		if _, ok := getValueFromD(doc, "$db"); !ok {
			doc = append(doc, bson.E{Key: "$db", Value: database})
		}
		return request{doc: doc}, nil
	default:
		return request{}, fmt.Errorf("unsupported opcode %d", op)
	}
}

func readCommand(buf *bytes.Buffer) (bson.D, error) {
	raw, err := readBSON(buf, maxCommandSize)
	if err != nil {
		return nil, err
	}
	var doc bson.D
	if err := bson.Unmarshal(raw, &doc); err != nil || len(doc) == 0 {
		return nil, errors.New("invalid or empty BSON command")
	}
	return doc, nil
}

// A body and its sequences may arrive in either order. RunCommand expects the
// write arrays inline, with the command name still the first key.
func readSections(buf *bytes.Buffer) (bson.D, error) {
	var doc, sequences bson.D
	for buf.Len() > 0 {
		kind, _ := buf.ReadByte()
		switch kind {
		case 0:
			if doc != nil {
				return nil, errors.New("duplicate OP_MSG body")
			}
			var err error
			doc, err = readCommand(buf)
			if err != nil {
				return nil, err
			}
		case 1:
			seq, err := readSequence(buf)
			if err != nil {
				return nil, err
			}
			if _, exists := getValueFromD(sequences, seq.Key); exists {
				return nil, errors.New("duplicate sequence")
			}
			sequences = append(sequences, seq)
		default:
			return nil, fmt.Errorf("unknown OP_MSG section %d", kind)
		}
	}
	if doc == nil {
		return nil, errors.New("missing OP_MSG body")
	}
	for _, seq := range sequences {
		_, exists := getValueFromD(doc, seq.Key)
		if exists || sequenceCommand[seq.Key] != doc[0].Key {
			return nil, errors.New("conflicting document sequence")
		}
	}
	return append(doc, sequences...), nil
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
