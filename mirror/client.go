package mirror

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"time"

	"finishy1995/mongo-adapter/protocol"

	"go.mongodb.org/mongo-driver/bson"
	bsonv2 "go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type startedKey struct{}

type executeFunc func(ctx context.Context, cmd protocol.MirrorCommand) (reply bson.Raw, started bool, err error)

// Connect uses the v2 SDK exclusively on the target. The driver chooses its
// own session, wire version, authentication and topology. Do not ping here:
// the primary must be usable while the target is offline.
func Connect(uri string, cfg Config) (*Verifier, error) {
	v, err := prepareTarget(uri, cfg)
	if err != nil {
		return nil, err
	}
	v.start(v.execute, v.disconnect)
	return v, nil
}

// Delay dispatch of recovered writes until every configured journal and
// driver has been initialized successfully.
func prepareTarget(uri string, cfg Config) (*Verifier, error) {
	v, err := openVerifier(cfg, uri)
	if err != nil {
		return nil, err
	}
	if v.halted() {
		return v, nil
	}
	monitor := &event.CommandMonitor{Started: func(ctx context.Context, _ *event.CommandStartedEvent) {
		if started, ok := ctx.Value(startedKey{}).(*atomic.Bool); ok {
			started.Store(true)
		}
	}}
	opts := options.Client().ApplyURI(uri).SetRetryReads(false).SetRetryWrites(false).SetMonitor(monitor)
	opts.SetServerMonitor(&event.ServerMonitor{ServerDescriptionChanged: func(e *event.ServerDescriptionChangedEvent) {
		// Keep the highest generation observed during a rolling target upgrade.
		for old := v.checker.targetWire.Load(); old < e.NewDescription.MaxWireVersion; old = v.checker.targetWire.Load() {
			if v.checker.targetWire.CompareAndSwap(old, e.NewDescription.MaxWireVersion) {
				break
			}
		}
	}})
	client, err := mongo.Connect(opts)
	if err != nil {
		v.closeLog()
		return nil, errors.New("cannot initialize mirror client, check target uri or -mirror-uri")
	}
	v.ping = func(ctx context.Context) error { return client.Ping(ctx, nil) }
	v.reads.client = client
	v.execute, v.disconnect = executor(client), client.Disconnect
	return v, nil
}

// Ping uses the existing pool. Never reconnect a stopped verification window.
func (v *Verifier) Ping(ctx context.Context) error {
	if v.halted() || v.ping == nil {
		return errors.New("mirror disconnected")
	}
	return v.ping(ctx)
}

func executor(client *mongo.Client) executeFunc {
	return func(ctx context.Context, cmd protocol.MirrorCommand) (bson.Raw, bool, error) {
		var started atomic.Bool
		ctx = context.WithValue(ctx, startedKey{}, &started)
		db := client.Database(cmd.Database)
		if cmd.Name == "find" || cmd.Name == "aggregate" {
			raw, err := readCursor(ctx, db, cmd)
			var serverErr mongo.CommandError
			if errors.As(err, &serverErr) && len(serverErr.Raw) > 0 {
				return bson.Raw(serverErr.Raw), started.Load(), nil
			}
			return raw, started.Load(), err
		}
		raw, err := db.RunCommand(ctx, bsonv2.Raw(cmd.BSON)).Raw()
		if len(raw) != 0 {
			// Server errors also have a BSON reply and must be compared.
			return bson.Raw(raw), started.Load(), nil
		}
		return nil, started.Load(), err
	}
}

// Let the v2 driver own getMore, session affinity and killCursors. The two
// deployments can use unrelated cursor IDs and completely different batches.
func readCursor(ctx context.Context, db *mongo.Database, cmd protocol.MirrorCommand) (bson.Raw, error) {
	cursor, err := db.RunCommandCursor(ctx, bsonv2.Raw(cmd.BSON))
	if err != nil {
		return nil, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = cursor.Close(cleanup)
	}()
	var size int
	docs := make([]bson.Raw, 0)
	for cursor.Next(ctx) {
		size += len(cursor.Current) + 24
		if size > maxResultSize {
			return nil, errLargeCursor
		}
		docs = append(docs, bytes.Clone(cursor.Current))
	}
	if err := cursor.Err(); err != nil {
		return nil, err
	}
	return cursorReply(docs)
}
