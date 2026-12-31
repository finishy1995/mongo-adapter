package protocol

import (
	"testing"

	"finishy1995/mongo-adapter/auth"
	"go.mongodb.org/mongo-driver/bson"
)

func TestInspectLogin(t *testing.T) {
	start := bson.D{{Key: "saslStart", Value: 1}, {Key: "mechanism", Value: auth.SHA256}, {Key: "payload", Value: []byte("n,,n=app,r=test")}, {Key: "$db", Value: "admin"}}
	packet := func(d bson.D) []byte { return frame(OP_MSG, msgBody(document(t, d))) }
	for _, req := range [][]byte{packet(start), frame(OP_QUERY, queryBody("admin.$cmd", document(t, start[:3])))} {
		c, ok := InspectLogin(req, "saslStart")
		if !ok || c.Database != "admin" || c.Mechanism != auth.SHA256 || len(c.Payload) == 0 {
			t.Fatal("valid start rejected")
		}
		for i := range len(req) {
			if _, ok := InspectLogin(req[:i], "saslStart"); ok {
				t.Fatal("truncated auth packet")
			}
		}
	}
	for _, req := range [][]byte{
		packet(start[:3]), packet(append(start, start[3])),
		packet(bson.D{start[0], start[1], start[3]}),
		packet(bson.D{start[0], {Key: "mechanism", Value: "PLAIN"}, start[2], start[3]}),
		packet(bson.D{start[0], start[1], {Key: "payload", Value: "text"}, start[3]}),
		packet(bson.D{{Key: "insert", Value: "saslStart"}, start[1], start[2], start[3]}),
		frame(OP_QUERY, queryBody("other.$cmd", document(t, start))),
		frame(OP_MSG, append(msgBody(document(t, start)), sequence("documents", document(t, start))...)),
	} {
		if _, ok := InspectLogin(req, "saslStart"); ok {
			t.Fatal("malformed login accepted")
		}
	}
	cont := bson.D{{Key: "saslContinue", Value: 1}, {Key: "conversationId", Value: 9}, start[2], start[3]}
	if c, ok := InspectLogin(packet(cont), "saslContinue"); !ok || c.ID != 9 {
		t.Fatal("valid continuation rejected")
	}
	if _, ok := InspectLogin(packet(bson.D{cont[0], start[2], start[3]}), "saslContinue"); ok {
		t.Fatal("missing conversation id accepted")
	}
}

func TestAuthenticatedUser(t *testing.T) {
	user := bson.M{"user": "app", "db": "admin"}
	for _, tc := range []struct {
		status int
		users  bson.A
		want   bool
	}{
		{1, nil, false}, {1, bson.A{}, false}, {1, bson.A{user, user}, false},
		{1, bson.A{"app"}, false}, {1, bson.A{bson.M{"user": "app"}}, false},
		{0, bson.A{user}, false}, {1, bson.A{user}, true},
	} {
		p, ok := AuthenticatedUser(encodeReply(bson.M{"ok": tc.status, "authInfo": bson.M{"authenticatedUsers": tc.users}}))
		if ok != tc.want || ok && (p.Database != "admin" || p.Username != "app") {
			t.Fatal(tc, p, ok)
		}
	}
}
