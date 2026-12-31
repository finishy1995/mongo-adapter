package network

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"finishy1995/mongo-adapter/auth"
	"finishy1995/mongo-adapter/routing"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// A credential-free control client can do discovery and health checks.
// Never use it for application commands when login inheritance is required.
type accountClients struct {
	store      *auth.Store
	base       *options.ClientOptions
	credential options.Credential
	mu         sync.Mutex
	clients    map[*auth.Account]*mongo.Client
}

var errTargetURI = errors.New("cannot initialize parsed target, check -uri or target settings")

func (b *Backend) ConnectParsed(ctx context.Context, route routing.Route, store *auth.Store) error {
	uri := route.URI
	var credential options.Credential
	u, err := url.Parse(uri)
	if err == nil {
		q := u.Query()
		for key := range q {
			switch strings.ToLower(key) {
			case "authsource":
				credential.AuthSource = q.Get(key)
			case "authmechanism":
				// The driver requires a username and password at URI parse
				// time for SCRAM. Supply the mechanism with the credential.
				mech := strings.ToUpper(q.Get(key))
				if mech == auth.SHA256 || mech == auth.SHA1 {
					credential.AuthMechanism = mech
					q.Del(key)
					u.RawQuery = q.Encode()
					uri = u.String()
				}
			}
		}
	}
	opts := options.Client().ApplyURI(uri).SetRetryReads(false).SetRetryWrites(false)
	if opts.Validate() != nil {
		return errTargetURI
	}
	if opts.Auth != nil {
		// Non-SCRAM mechanisms always have their own explicit configuration.
		if opts.Auth.AuthMechanism != "" {
			if route.Username != "" || route.Password != "" || credential.AuthMechanism != "" {
				return errTargetURI
			}
			return b.connect(ctx, opts)
		}
		credential.Username = opts.Auth.Username
		credential.Password, credential.PasswordSet = opts.Auth.Password, opts.Auth.PasswordSet
	}
	if route.Username != "" {
		credential.Username = route.Username
	}
	if route.Password != "" {
		credential.Password, credential.PasswordSet = route.Password, true
	}
	switch {
	case credential.Username != "" && credential.PasswordSet:
		if credential.AuthSource == "" && opts.Auth != nil {
			credential.AuthSource = opts.Auth.AuthSource
		}
		if credential.AuthSource == "" && u != nil {
			credential.AuthSource = strings.TrimPrefix(u.Path, "/")
		}
		opts.SetAuth(credential)
	case store != nil:
		opts.Auth = nil
		b.accounts = &accountClients{store: store, base: opts, credential: credential, clients: make(map[*auth.Account]*mongo.Client)}
	case credential.Username != "" || credential.PasswordSet || credential.AuthMechanism != "":
		return errTargetURI
	}
	return b.connect(ctx, opts)
}

func (b *Backend) connect(ctx context.Context, opts *options.ClientOptions) error {
	client, err := mongo.Connect(ctx, opts)
	if err != nil {
		return errTargetURI
	}
	b.Client = client
	return nil
}

func (b *Backend) applicationClient(ctx context.Context, account *auth.Account) (*mongo.Client, error) {
	p := b.accounts
	if p == nil {
		return b.Client, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.store.Active(account) {
		return nil, auth.ErrLogin
	}
	if c := p.clients[account]; c != nil {
		return c, nil
	}
	cred := p.credential
	if cred.Username == "" {
		cred.Username = account.Username
	}
	if cred.AuthSource == "" {
		cred.AuthSource = account.Database
	}
	if !cred.PasswordSet {
		password, err := p.store.Credential(account)
		if err != nil {
			return nil, err
		}
		cred.Password, cred.PasswordSet = password, true
	}
	c, err := mongo.Connect(ctx, p.base, options.Client().SetAuth(cred))
	if err != nil {
		return nil, auth.ErrLogin
	}
	p.clients[account] = c
	return c, nil
}

// Discard revoked pools even if the user never issues another request.
// The owning generation calls this after rotation and on final retirement.
func (b *Backend) CloseAccounts(all bool) {
	p := b.accounts
	if p == nil {
		return
	}
	var stale []*mongo.Client
	p.mu.Lock()
	for account, client := range p.clients {
		if all || !p.store.Active(account) {
			delete(p.clients, account)
			stale = append(stale, client)
		}
	}
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, client := range stale {
		_ = client.Disconnect(ctx)
	}
}
