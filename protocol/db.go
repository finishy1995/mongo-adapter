package protocol

import (
	"context"
	"errors"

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

// RegisterMongoDB installs the upstream before serving and returns the previous client.
func RegisterMongoDB(client *mongo.Client) *mongo.Client {
	previous := db
	db = client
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
	client := db
	db = nil
	if client == nil {
		return nil
	}
	return client.Disconnect(ctx)
}
