package protocol

import (
	"context"
	"strings"

	"finishy1995/mongo-adapter/library/log"

	"go.mongodb.org/mongo-driver/bson"
)

var exposeAddr = "127.0.0.1:27017"

func RegisterExposeAddress(addr string) {
	exposeAddr = addr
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

func messageHandle(message bson.D) bson.M {
	if db == nil {
		return bson.M{"ok": 0, "errmsg": "MongoDB server connection error"}
	}
	cmd := commandDocument(message)
	if len(cmd) == 0 || cmd[0].Key == "" {
		return bson.M{"ok": 0, "errmsg": "Missing command"}
	}

	database := getDBFromD(message)
	name := cmd[0].Key
	handshake := false
	switch name {
	case "getnonce":
		// Legacy compatibility only. This does not authenticate a client.
		return bson.M{"nonce": getRandomString(16), "ok": 1}
	case "ismaster", "isMaster", "hello":
		handshake = true
		database = "admin"
		cmd = bson.D{{Key: name, Value: 1}}
	}

	var result bson.M
	err := db.Database(database).RunCommand(context.Background(), cmd).Decode(&result)
	if err != nil {
		log.Warnf("MongoDB command %s failed: %T", name, err)
		return bson.M{"ok": 0, "errmsg": err.Error()}
	}
	if !handshake {
		return result
	}

	// Advertise only the adapter, even when the upstream is a replica set.
	response := bson.M{
		"ok": 1, "hosts": []string{exposeAddr}, "primary": exposeAddr, "me": exposeAddr,
	}
	if name == "hello" {
		response["isWritablePrimary"] = true
	} else {
		response["ismaster"] = true
	}
	for _, key := range []string{"minWireVersion", "maxWireVersion", "logicalSessionTimeoutMinutes", "maxBsonObjectSize", "maxMessageSizeBytes", "maxWriteBatchSize"} {
		if v, ok := result[key]; ok {
			response[key] = v
		}
	}
	return response
}
