package mongodb

import (
	"context"
	"errors"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/m0wfo/plume/internal/store"
)

type directory struct{ accounts, addresses *mongo.Collection }

type accountDoc struct {
	ID       store.AccountID `bson:"_id"`
	Version  int             `bson:"v"`
	Issuer   string          `bson:"issuer,omitempty"`
	Subject  string          `bson:"subject,omitempty"`
	LoginKey string          `bson:"loginKey"` // unique
	Disabled bool            `bson:"disabled"`
	Created  time.Time       `bson:"createdAt"`
}

type addressDoc struct {
	Address string          `bson:"_id"`
	Version int             `bson:"v"`
	Account store.AccountID `bson:"accountId"`
}

func (c *Client) setUpDirectory(ctx context.Context) error {
	return errors.Join(
		createCollection(ctx, c.shared(), "accounts", index{unique: true, fields: []string{"loginKey"}}),
		createCollection(ctx, c.shared(), "addresses", index{fields: []string{"accountId"}}),
	)
}

func loginKey(login store.Login) string { return login.Issuer + " " + login.Subject }

// noLogin is the login key of an account that has no login. An empty one could
// exist only once.
func noLogin(id store.AccountID) string { return "#" + string(id) }

func (doc accountDoc) entry() store.DirectoryEntry {
	return store.DirectoryEntry{
		ID:        doc.ID,
		Login:     store.Login{Issuer: doc.Issuer, Subject: doc.Subject},
		Disabled:  doc.Disabled,
		CreatedAt: doc.Created.UTC(),
	}
}

func (d *directory) Find(ctx context.Context, address string) (store.DirectoryEntry, error) {
	var doc addressDoc
	if err := d.addresses.FindOne(ctx, bson.D{{Key: "_id", Value: address}}).Decode(&doc); err != nil {
		return store.DirectoryEntry{}, noAccount(err)
	}
	return d.findAccount(ctx, bson.D{{Key: "_id", Value: doc.Account}})
}

func (d *directory) FindLogin(ctx context.Context, login store.Login) (store.DirectoryEntry, error) {
	return d.findAccount(ctx, bson.D{{Key: "loginKey", Value: loginKey(login)}})
}

func (d *directory) findAccount(ctx context.Context, filter bson.D) (store.DirectoryEntry, error) {
	var doc accountDoc
	if err := d.accounts.FindOne(ctx, filter).Decode(&doc); err != nil {
		return store.DirectoryEntry{}, noAccount(err)
	}
	return doc.entry(), nil
}

func noAccount(err error) error {
	if errors.Is(err, mongo.ErrNoDocuments) {
		return store.ErrNoAccount
	}
	return err
}

func (d *directory) Address(ctx context.Context, id store.AccountID) (string, error) {
	var doc addressDoc
	err := d.addresses.FindOne(ctx, bson.D{{Key: "accountId", Value: id}}).Decode(&doc)
	return doc.Address, noAccount(err)
}

func (d *directory) Add(ctx context.Context, address string, entry store.DirectoryEntry) error {
	doc := accountDoc{
		ID:       entry.ID,
		Version:  schemaVersion,
		Issuer:   entry.Login.Issuer,
		Subject:  entry.Login.Subject,
		LoginKey: loginKey(entry.Login),
		Disabled: entry.Disabled,
		Created:  entry.CreatedAt,
	}
	if entry.Login == (store.Login{}) {
		doc.LoginKey = noLogin(entry.ID)
	}
	return conflict(transact(ctx, d.accounts.Database().Client(), func(ctx context.Context) error {
		if _, err := d.accounts.InsertOne(ctx, doc); err != nil {
			return err
		}
		_, err := d.addresses.InsertOne(ctx, addressDoc{address, schemaVersion, entry.ID})
		return err
	}))
}

// conflict translates the error of a unique index.
func conflict(err error) error {
	if mongo.IsDuplicateKeyError(err) {
		return store.ErrConflict
	}
	return err
}

func (d *directory) Link(ctx context.Context, id store.AccountID, login store.Login) error {
	result, err := d.accounts.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: id}, {Key: "loginKey", Value: noLogin(id)}},
		set(bson.D{
			{Key: "issuer", Value: login.Issuer},
			{Key: "subject", Value: login.Subject},
			{Key: "loginKey", Value: loginKey(login)},
		}))
	if err != nil || result.MatchedCount == 1 {
		return conflict(err)
	}
	entry, err := d.findAccount(ctx, bson.D{{Key: "_id", Value: id}})
	if err == nil && entry.Login != login {
		err = store.ErrConflict
	}
	return err
}

func (d *directory) Move(ctx context.Context, id store.AccountID, address string) error {
	return conflict(transact(ctx, d.accounts.Database().Client(), func(ctx context.Context) error {
		if _, err := d.addresses.DeleteMany(ctx, bson.D{{Key: "accountId", Value: id}}); err != nil {
			return err
		}
		_, err := d.addresses.InsertOne(ctx, addressDoc{address, schemaVersion, id})
		return err
	}))
}

func (d *directory) SetDisabled(ctx context.Context, id store.AccountID, disabled bool) error {
	result, err := d.accounts.UpdateOne(ctx, bson.D{{Key: "_id", Value: id}}, set(bson.D{{Key: "disabled", Value: disabled}}))
	if err == nil && result.MatchedCount == 0 {
		err = store.ErrNoAccount
	}
	return err
}

func (d *directory) List(ctx context.Context) ([]store.DirectoryEntry, error) {
	docs, err := find[accountDoc](ctx, d.accounts, bson.D{})
	entries := make([]store.DirectoryEntry, len(docs))
	for i, doc := range docs {
		entries[i] = doc.entry()
	}
	return entries, err
}
