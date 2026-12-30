package protocol

import (
	"context"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

var db *mongo.Client

func RegisterMongoDB(client *mongo.Client) {
	db = client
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
