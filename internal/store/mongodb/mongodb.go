// Package mongodb keeps accounts and everything about mail except the raw
// messages in a database that speaks the MongoDB protocol. It is made for
// DocumentDB, and uses only what decisions/0000-data-model.md allows, so that
// Invar can replace it.
package mongodb

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"

	"github.com/m0wfo/plume/internal/store"
)

const (
	// timeout is how long an operation, or a whole transaction, may take. If a plume
	// process dies in the middle of a transaction, DocumentDB keeps the account
	// locked for 30 seconds. Others that want to write should wait for that.
	timeout = 45 * time.Second
	// connectTimeout is how long to look for a server that can be reached.
	connectTimeout = 10 * time.Second
	// schemaVersion is saved in every document.
	schemaVersion = 1
)

// Error codes of the server.
const (
	codeNamespaceExists = 48
	codeWriteConflict   = 112
)

// Client is a connection to the database server. All accounts share it.
type Client struct {
	client *mongo.Client
	prefix string
}

// Connect connects to the server at a mongodb:// URI. The shared database is
// called prefix, and each account's database prefix_ and the account ID.
func Connect(ctx context.Context, uri, prefix string) (*Client, error) {
	return connect(ctx, options.Client().ApplyURI(uri), prefix)
}

func connect(ctx context.Context, opts *options.ClientOptions, prefix string) (*Client, error) {
	opts.SetAppName("plume").
		SetTimeout(timeout).
		SetServerSelectionTimeout(connectTimeout).
		// Reads must see every write that came before, which a secondary doesn't
		// promise. Connection strings from cloud providers often ask for one.
		SetReadPreference(readpref.Primary())
	client, err := mongo.Connect(opts)
	if err != nil {
		return nil, err
	}
	c := &Client{client: client, prefix: prefix}
	err = client.Ping(ctx, nil)
	if err == nil {
		err = c.setUpDirectory(ctx)
	}
	if err != nil {
		_ = client.Disconnect(context.WithoutCancel(ctx))
		return nil, err
	}
	return c, nil
}

// Close closes all connections.
func (c *Client) Close(ctx context.Context) error { return c.client.Disconnect(ctx) }

// Directory returns the directory in the shared database.
func (c *Client) Directory() store.Directory {
	return &directory{accounts: c.shared().Collection("accounts"), addresses: c.shared().Collection("addresses")}
}

// Meta returns the databases of the accounts.
func (c *Client) Meta() store.MetaStore { return metaStore{c} }

func (c *Client) shared() *mongo.Database { return c.client.Database(c.prefix) }

// account returns the database of one account. This is the only place that knows
// how to reach it.
func (c *Client) account(id store.AccountID) *mongo.Database {
	return c.client.Database(c.prefix + "_" + string(id))
}

// index describes an index on some fields. A field that starts with "-" is in
// descending order.
type index struct {
	unique bool
	fields []string
}

// createCollection creates a collection and its indexes, unless they exist.
// Transactions can't always create collections.
func createCollection(ctx context.Context, db *mongo.Database, name string, indexes ...index) error {
	if err := db.CreateCollection(ctx, name); err != nil && !hasCode(err, codeNamespaceExists) {
		return fmt.Errorf("creating %s: %w", name, err)
	}
	if len(indexes) == 0 {
		return nil
	}
	models := make([]mongo.IndexModel, len(indexes))
	for i, index := range indexes {
		var keys bson.D
		for _, field := range index.fields {
			if field[0] == '-' {
				keys = append(keys, bson.E{Key: field[1:], Value: -1})
			} else {
				keys = append(keys, bson.E{Key: field, Value: 1})
			}
		}
		models[i] = mongo.IndexModel{Keys: keys}
		if index.unique {
			models[i].Options = options.Index().SetUnique(true)
		}
	}
	if _, err := db.Collection(name).Indexes().CreateMany(ctx, models); err != nil {
		return fmt.Errorf("creating the indexes of %s: %w", name, err)
	}
	return nil
}

func hasCode(err error, code int) bool {
	var serverError mongo.ServerError
	return errors.As(err, &serverError) && serverError.HasErrorCode(code)
}

func set(fields any) bson.D { return bson.D{{Key: "$set", Value: fields}} }
