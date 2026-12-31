package protocol

import (
	"context"
	"strings"

	"finishy1995/mongo-adapter/library/log"

	"go.mongodb.org/mongo-driver/bson"
)

var exposeAddr = "127.0.0.1:27017"

// RegisterExposeAddress sets the discovery address and returns the previous address.
func RegisterExposeAddress(addr string) string {
	previous := exposeAddr
	exposeAddr = addr
	return previous
}

func getValueFromD(doc bson.D, key string) (interface{}, bool) {
	for _, e := range doc {
		if e.Key == key {
			return e.Value, true
		}
	}
	return nil, false
}

func getDBFromD(message bson.D) string {
	value, _ := getValueFromD(message, "$db")
	if name, ok := value.(string); ok && name != "" {
		return name
	}
	return "admin"
}

// Preserve BSON key order. The driver supplies the upstream database and session.
func commandDocument(message bson.D) bson.D {
	cmd := make(bson.D, 0, len(message))
	for _, e := range message {
		if e.Key != "lsid" && !strings.HasPrefix(e.Key, "$") {
			cmd = append(cmd, e)
		}
	}
	return cmd
}

func encodeReply(doc bson.M) bson.Raw {
	raw, err := bson.Marshal(doc)
	if err != nil {
		log.Errorf("Error marshaling response: %v", err)
		return nil
	}
	return raw
}

func messageHandle(message bson.D) bson.Raw {
	result, _ := handleCommand(context.Background(), message)
	return result
}

func handleCommand(ctx context.Context, message bson.D) (bson.Raw, error) {
	if clientFor(ctx) == nil {
		return encodeReply(bson.M{"ok": 0, "errmsg": "MongoDB server connection error"}), nil
	}
	cmd := commandDocument(message)
	if len(cmd) == 0 || cmd[0].Key == "" {
		return encodeReply(bson.M{"ok": 0, "errmsg": "Missing command"}), nil
	}

	database := getDBFromD(message)
	name := cmd[0].Key
	handshake := false
	switch name {
	case "getnonce":
		// Legacy compatibility only. This does not authenticate a client.
		return encodeReply(bson.M{"nonce": getRandomString(16), "ok": 1}), nil
	case "ismaster", "isMaster", "hello":
		handshake = true
		database = "admin"
		cmd = bson.D{{Key: name, Value: 1}}
	}

	return runCommand(ctx, database, name, cmd, handshake)
}

// A driver error without server BSON has an unknown primary outcome. The
// synthetic client error must never authorize skipping a mirrored mutation.
func runCommand(ctx context.Context, database, name string, cmd any, handshake bool) (bson.Raw, error) {
	// The driver also returns the original BSON on command and write errors.
	// Preserve error codes, partial results, BSON types and nested key order.
	result, err := databaseFor(clientFor(ctx), database).RunCommand(ctx, cmd).Raw()
	if err != nil {
		log.Warnf("MongoDB command %s failed: %T", name, err)
		if len(result) == 0 {
			return encodeReply(bson.M{"ok": 0, "errmsg": err.Error()}), err
		}
		return result, nil
	}
	if !handshake {
		return result, nil
	}
	return helloReply(ctx, name, result, ctx.Value(liveHelloKey{}) == true, nil), nil
}

type exposureKey struct{}

// WithExposure confines discovery to the current configuration snapshot.
func WithExposure(ctx context.Context, address string) context.Context {
	return context.WithValue(ctx, exposureKey{}, address)
}

func helloReply(ctx context.Context, name string, result bson.Raw, replica bool, mechanisms any) bson.Raw {
	address, ok := ctx.Value(exposureKey{}).(string)
	if !ok || address == "" {
		address = exposeAddr
	}
	// Advertise only the adapter, even when the upstream is a replica set.
	response := bson.M{
		"ok": 1, "hosts": []string{address}, "primary": address, "me": address,
	}
	if mechanisms != nil {
		response["saslSupportedMechs"] = mechanisms
	}
	if replica {
		if setName, ok := result.Lookup("setName").StringValueOK(); ok && setName != "" {
			response["setName"] = setName
		}
	}
	if name == "hello" {
		response["isWritablePrimary"] = true
	} else {
		response["ismaster"] = true
	}
	for _, key := range []string{"minWireVersion", "maxWireVersion", "logicalSessionTimeoutMinutes", "maxBsonObjectSize"} {
		if v, err := result.LookupErr(key); err == nil {
			response[key] = v
		}
	}
	// Let the SDK split batches so it preserves ordering, indexes and partial
	// errors across requests. Never increase a smaller limit from the server.
	for key, limit := range map[string]int64{"maxMessageSizeBytes": maxCommandSize, "maxWriteBatchSize": maxInlineBatch} {
		if n, ok := result.Lookup(key).AsInt64OK(); ok {
			response[key] = int32(min(n, limit))
		}
	}
	return encodeReply(response)
}
