package protocol

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"

	"go.mongodb.org/mongo-driver/bson"
)

// readCString reads a C-style string from the provided buffer
func readCString(buf *bytes.Buffer) (string, error) {
	str, err := buf.ReadString(0)
	if err != nil {
		return "", err
	}
	// Remove the null terminator
	return str[:len(str)-1], nil
}

// 生成一个随机字符串
func getRandomString(length int) string {
	const charset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, length)
	for i := range b {
		b[i] = charset[rand.Intn(len(charset))]
	}
	return string(b)
}

// Read a single document without allocating based on an untrusted length.
func readBSONBytes(buf *bytes.Buffer) (bson.Raw, error) {
	return readBSON(buf, maxDocumentSize)
}

func readBSON(buf *bytes.Buffer, limit int) (bson.Raw, error) {
	if buf.Len() < 4 {
		return nil, fmt.Errorf("missing BSON length")
	}
	n := int(binary.LittleEndian.Uint32(buf.Bytes()))
	if n < 5 || n > buf.Len() || n > limit {
		return nil, fmt.Errorf("invalid BSON length %d", n)
	}
	raw := bson.Raw(buf.Next(n))
	if raw[n-1] != 0 {
		return nil, fmt.Errorf("missing BSON terminator")
	}
	return raw, nil
}
