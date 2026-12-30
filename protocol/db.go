package protocol

import (
	"context"
	"errors"
	"sync/atomic"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func Ping(ctx context.Context) error {
	if db == nil {
		return errors.New("MongoDB client unavailable")
	}
	return db.Ping(ctx, nil)
}

var db *mongo.Client

// Keep a single reusable handle for the common case. Client-supplied names
// must not grow a cache, and a new client must never reuse the old handle.
var recentDatabase atomic.Pointer[mongo.Database]

func databaseFor(db *mongo.Client, name string) *mongo.Database {
	if d := recentDatabase.Load(); d != nil && d.Client() == db && d.Name() == name {
		return d
	}
	d := db.Database(name)
	recentDatabase.Store(d)
	return d
}

// RegisterMongoDB installs the upstream before serving and returns the previous client.
func RegisterMongoDB(client *mongo.Client) *mongo.Client {
	previous := db
	db = client
	recentDatabase.Store(nil)
	return previous
}

func RegisterMongoDBByURI(uri string) error {
	client, err := mongo.Connect(context.Background(), options.Client().ApplyURI(uri))
	if err != nil {
		return err
	}
	RegisterMongoDB(client)
	return nil
}

// DisconnectMongoDB releases the upstream client after the listener has stopped.
func DisconnectMongoDB(ctx context.Context) error {
	client := RegisterMongoDB(nil)
	if client == nil {
		return nil
	}
	return client.Disconnect(ctx)
}

// Multi-target workers bind a client to one command, never to the process.
// Keep the historical default for standalone translation and its embedders.
type clientKey struct{}

func WithClient(ctx context.Context, client *mongo.Client) context.Context {
	return context.WithValue(ctx, clientKey{}, client)
}

func clientFor(ctx context.Context) *mongo.Client {
	if c, ok := ctx.Value(clientKey{}).(*mongo.Client); ok {
		return c
	}
	return db
}
