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

func commandSucceeded(result bson.Raw) bool {
	if result.Lookup("writeConcernError").Type != 0 || result.Lookup("writeErrors", "0").Type != 0 {
		return false
	}
	if n, ok := result.Lookup("nErrors").AsInt64OK(); ok && n > 0 {
		return false
	}
	return commandOK(result)
}

func commandOK(result bson.Raw) bool {
	ok := result.Lookup("ok")
	if b, valid := ok.BooleanOK(); valid {
		return b
	}
	if f, valid := ok.DoubleOK(); valid {
		return f == 1
	}
	n, valid := ok.AsInt64OK()
	return valid && n == 1
}

// ObserveReply emits only the value snapshot for raw primary traffic.
func ObserveReply(hook Hook, name string, duration time.Duration, frame []byte) {
	runHook(hook, RequestEvent{Command: name, Duration: duration, Success: commandSucceeded(ReplyDocument(frame, false))})
}
