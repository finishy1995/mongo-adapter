package protocol

import (
	"time"

	"finishy1995/mongo-adapter/library/log"

	"go.mongodb.org/mongo-driver/bson"
)

// RequestEvent is a value snapshot. Hooks never see credentials or BSON payloads.
type RequestEvent struct {
	Command  string
	Duration time.Duration
	Success  bool
}

// Hook runs on the connection's event loop. Implementations must be fast and
// safe for concurrent use. A broken observer must not break the client stream.
type Hook func(RequestEvent)

func runHook(hook Hook, event RequestEvent) {
	defer func() {
		if r := recover(); r != nil {
			log.Errorf("Request hook failed: %v", r)
		}
	}()
	hook(event)
}

func commandSucceeded(result bson.M) bool {
	if _, ok := result["writeConcernError"]; ok {
		return false
	}
	if errs, ok := result["writeErrors"].(bson.A); ok && len(errs) > 0 {
		return false
	}
	switch result["ok"] {
	case 1, int32(1), int64(1), float64(1), true:
		return true
	}
	return false
}
