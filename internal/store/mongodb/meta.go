package mongodb

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/m0wfo/plume/internal/store"
)

type metaStore struct{ client *Client }

func (s metaStore) Open(ctx context.Context, id store.AccountID) (store.MetaDB, error) {
	db := s.client.account(id)
	m := &metaDB{reader{
		counters:  db.Collection("account"),
		mailboxes: db.Collection("mailboxes"),
		emails:    db.Collection("emails"),
	}}
	var counters countersDoc
	err := m.counters.FindOne(ctx, byID(countersID)).Decode(&counters)
	switch {
	case errors.Is(err, mongo.ErrNoDocuments):
		return m, setUpAccount(ctx, db)
	case err != nil:
		return nil, err
	case counters.Version > schemaVersion:
		return nil, fmt.Errorf("a newer version of plume has changed the database of account %s", id)
	}
	return m, nil
}

// setUpAccount prepares a new account's database. Its counters come last,
// because they show that the rest is there.
func setUpAccount(ctx context.Context, db *mongo.Database) error {
	if err := createCollection(ctx, db, "account"); err != nil {
		return err
	}
	if err := createCollection(ctx, db, "mailboxes",
		index{unique: true, fields: []string{"modSeq"}},
		index{unique: true, fields: []string{"nameKey"}},
	); err != nil {
		return err
	}
	if err := createCollection(ctx, db, "emails",
		index{unique: true, fields: []string{"modSeq"}},
		index{unique: true, fields: []string{"uidKeys"}},
		index{fields: []string{"placements.mailboxId", "-receivedAt", "_id"}},
		index{fields: []string{"threadId", "receivedAt"}},
		index{fields: []string{"threadKeys"}},
		index{fields: []string{"deliveryKey"}},
		index{fields: []string{"blobId"}},
		index{fields: []string{"destroyedAt"}},
	); err != nil {
		return err
	}
	_, err := db.Collection("account").InsertOne(ctx, countersDoc{ID: countersID, Version: schemaVersion})
	if mongo.IsDuplicateKeyError(err) {
		return nil // another process was faster
	}
	return err
}

type metaDB struct{ reader }

func (db *metaDB) Update(ctx context.Context, fn func(tx store.MetaTx) error) error {
	return transact(ctx, db.counters.Database().Client(), func(sessionCtx context.Context) error {
		// This makes all other transactions on the account wait or fail until this
		// one ends, so everything it reads after this is the latest.
		var counters countersDoc
		err := db.counters.FindOneAndUpdate(sessionCtx, byID(countersID),
			bson.D{{Key: "$inc", Value: bson.D{{Key: "transactions", Value: int64(1)}}}},
			options.FindOneAndUpdate().SetReturnDocument(options.After),
		).Decode(&counters)
		if err != nil {
			return err
		}
		t := &tx{reader: db.reader, account: counters.record()}
		t.session = mongo.SessionFromContext(sessionCtx)
		if err := fn(t); err != nil {
			return err
		}
		if !t.wrote {
			return errNothingToCommit
		}
		return nil
	})
}

// reader implements store.MetaReader, in a transaction if session is set.
type reader struct {
	counters, mailboxes, emails *mongo.Collection
	session                     *mongo.Session
}

func (r reader) with(ctx context.Context) context.Context {
	if r.session == nil {
		return ctx
	}
	return mongo.NewSessionContext(ctx, r.session)
}

func byID[ID ~string](id ID) bson.D { return bson.D{{Key: "_id", Value: id}} }

func in[T any](field string, values []T) bson.D {
	return bson.D{{Key: field, Value: bson.D{{Key: "$in", Value: values}}}}
}

func (r reader) Account(ctx context.Context) (store.AccountRecord, error) {
	var doc countersDoc
	err := r.counters.FindOne(r.with(ctx), byID(countersID)).Decode(&doc)
	return doc.record(), err
}

func (r reader) Mailboxes(ctx context.Context) ([]store.MailboxRecord, error) {
	docs, err := find[mailboxDoc](r.with(ctx), r.mailboxes, bson.D{})
	records := convert(docs, mailboxDoc.record)
	slices.SortFunc(records, func(a, b store.MailboxRecord) int { return cmp.Compare(a.Created, b.Created) })
	return records, err
}

func (r reader) findEmails(ctx context.Context, filter bson.D, opts ...options.Lister[options.FindOptions]) ([]store.EmailRecord, error) {
	docs, err := find[emailDoc](r.with(ctx), r.emails, filter, opts...)
	return convert(docs, emailDoc.record), err
}

func (r reader) Emails(ctx context.Context, ids []store.EmailID) ([]store.EmailRecord, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return r.findEmails(ctx, in("_id", ids))
}

func (r reader) Index(ctx context.Context, id store.MailboxID) ([]store.IndexEntry, error) {
	docs, err := find[emailDoc](r.with(ctx), r.emails, bson.D{{Key: "placements.mailboxId", Value: id}},
		options.Find().SetProjection(bson.D{
			{Key: "placements", Value: 1},
			{Key: "keywords", Value: 1},
			{Key: "size", Value: 1},
			{Key: "receivedAt", Value: 1},
			{Key: "modSeq", Value: 1},
		}))
	if err != nil {
		return nil, err
	}
	entries := make([]store.IndexEntry, 0, len(docs))
	for _, doc := range docs {
		for _, p := range doc.Placements {
			if p.Mailbox == id {
				entries = append(entries, store.IndexEntry{
					UID:        store.UID(p.UID),
					ID:         doc.ID,
					Keywords:   doc.Keywords,
					Deleted:    p.Deleted,
					Size:       doc.Size,
					ReceivedAt: doc.ReceivedAt.UTC(),
					Changed:    doc.Changed,
				})
			}
		}
	}
	slices.SortFunc(entries, func(a, b store.IndexEntry) int { return cmp.Compare(a.UID, b.UID) })
	return entries, nil
}

func (r reader) List(ctx context.Context, id store.MailboxID) ([]store.Email, error) {
	filter := exists
	if id != "" {
		filter = bson.D{{Key: "placements.mailboxId", Value: id}} // which destroyed emails don't have
	}
	records, err := r.findEmails(ctx, filter, options.Find().SetProjection(bson.D{
		{Key: "blobId", Value: 1},
		{Key: "size", Value: 1},
		{Key: "threadId", Value: 1},
		{Key: "receivedAt", Value: 1},
		{Key: "placements", Value: 1},
		{Key: "keywords", Value: 1},
		{Key: "createdModSeq", Value: 1},
		{Key: "modSeq", Value: 1},
		{Key: "parser", Value: 1},
		{Key: "hasAttachment", Value: 1},
	}))
	return convert(records, func(r store.EmailRecord) store.Email { return r.Email }), err
}

// exists matches what isn't destroyed.
var exists = bson.D{{Key: "destroyedAt", Value: bson.D{{Key: "$exists", Value: false}}}}

func (r reader) EmailsInThreads(ctx context.Context, ids []store.ThreadID) ([]store.EmailRecord, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return r.findEmails(ctx, append(in("threadId", ids), exists...))
}

func (r reader) EmailsByThreadKey(ctx context.Context, keys []string) ([]store.EmailRecord, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	return r.findEmails(ctx, in("threadKeys", keys))
}

func (r reader) EmailsByDeliveryKey(ctx context.Context, key string) ([]store.EmailRecord, error) {
	return r.findEmails(ctx, bson.D{{Key: "deliveryKey", Value: key}})
}

func (r reader) EmailsByBlob(ctx context.Context, ids []store.BlobID) ([]store.EmailRecord, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return r.findEmails(ctx, in("blobId", ids))
}

func (r reader) EmailsChangedAfter(ctx context.Context, since store.ModSeq, limit int) ([]store.EmailRecord, error) {
	return r.findEmails(ctx, bson.D{{Key: "modSeq", Value: bson.D{{Key: "$gt", Value: since}}}},
		options.Find().SetSort(bson.D{{Key: "modSeq", Value: 1}}).SetLimit(int64(limit)))
}

func (r reader) EmailsDestroyedBefore(ctx context.Context, t time.Time) ([]store.EmailRecord, error) {
	return r.findEmails(ctx, bson.D{{Key: "destroyedAt", Value: bson.D{{Key: "$lt", Value: t}}}})
}

// tx is a transaction that has raised the account's counter.
type tx struct {
	reader
	account store.AccountRecord
	wrote   bool
}

func (t *tx) Account(context.Context) (store.AccountRecord, error) { return t.account, nil }

func (t *tx) PutAccount(ctx context.Context, account store.AccountRecord) error {
	t.account, t.wrote = account, true
	_, err := t.counters.UpdateOne(t.with(ctx), byID(countersID), set(bson.D{
		{Key: "historyId", Value: account.History},
		{Key: "modSeq", Value: account.ModSeq},
		{Key: "changesFloor", Value: account.ChangesFloor},
		{Key: "lastUidValidity", Value: int64(account.LastUIDValidity)},
		{Key: "usedBytes", Value: account.UsedBytes},
	}))
	return err
}

func (t *tx) PutMailbox(ctx context.Context, m store.MailboxRecord) error {
	return t.put(ctx, t.mailboxes, string(m.ID), newMailboxDoc(m))
}

func (t *tx) PutEmail(ctx context.Context, email store.EmailRecord) error {
	return t.put(ctx, t.emails, string(email.ID), newEmailDoc(email))
}

func (t *tx) put(ctx context.Context, c *mongo.Collection, id string, doc any) error {
	t.wrote = true
	_, err := c.ReplaceOne(t.with(ctx), byID(id), doc, options.Replace().SetUpsert(true))
	return err
}

func (t *tx) DeleteMailbox(ctx context.Context, id store.MailboxID) error {
	return t.delete(ctx, t.mailboxes, string(id))
}

func (t *tx) DeleteEmail(ctx context.Context, id store.EmailID) error {
	return t.delete(ctx, t.emails, string(id))
}

func (t *tx) delete(ctx context.Context, c *mongo.Collection, id string) error {
	t.wrote = true
	_, err := c.DeleteOne(t.with(ctx), byID(id))
	return err
}
