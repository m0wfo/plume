// Package memory is a storage backend that keeps everything in memory, until the
// process ends.
package memory

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"iter"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/m0wfo/plume/internal/store"
)

// New returns an empty backend.
func New() store.Backend {
	return store.Backend{
		Directory: &directory{
			entries:   make(map[store.AccountID]store.DirectoryEntry),
			addresses: make(map[string]store.AccountID),
		},
		Meta:  &metaStore{dbs: make(map[store.AccountID]*metaDB)},
		Blobs: &blobStore{blobs: make(map[string]blob)},
	}
}

type directory struct {
	mu        sync.RWMutex
	entries   map[store.AccountID]store.DirectoryEntry
	addresses map[string]store.AccountID
}

func (d *directory) Find(_ context.Context, address string) (store.DirectoryEntry, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	id, ok := d.addresses[address]
	if !ok {
		return store.DirectoryEntry{}, store.ErrNoAccount
	}
	return d.entries[id], nil
}

func (d *directory) Address(_ context.Context, id store.AccountID) (string, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for address, owner := range d.addresses {
		if owner == id {
			return address, nil
		}
	}
	return "", store.ErrNoAccount
}

func (d *directory) Add(_ context.Context, address string, entry store.DirectoryEntry) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.addresses[address]; ok || d.taken(entry.Login) {
		return store.ErrConflict
	}
	d.entries[entry.ID] = entry
	d.addresses[address] = entry.ID
	return nil
}

func (d *directory) Link(_ context.Context, id store.AccountID, login store.Login) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry, ok := d.entries[id]
	switch {
	case !ok:
		return store.ErrNoAccount
	case entry.Login == login:
		return nil
	case entry.Login != (store.Login{}) || d.taken(login):
		return store.ErrConflict
	}
	entry.Login = login
	d.entries[id] = entry
	return nil
}

// taken reports whether an account has the login. d.mu must be held.
func (d *directory) taken(login store.Login) bool {
	for _, entry := range d.entries {
		if entry.Login == login && login != (store.Login{}) {
			return true
		}
	}
	return false
}

func (d *directory) FindLogin(_ context.Context, login store.Login) (store.DirectoryEntry, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for _, entry := range d.entries {
		if entry.Login == login && login != (store.Login{}) {
			return entry, nil
		}
	}
	return store.DirectoryEntry{}, store.ErrNoAccount
}

func (d *directory) Move(_ context.Context, id store.AccountID, address string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if owner, ok := d.addresses[address]; ok && owner != id {
		return store.ErrConflict
	}
	maps.DeleteFunc(d.addresses, func(_ string, owner store.AccountID) bool { return owner == id })
	d.addresses[address] = id
	return nil
}

func (d *directory) SetDisabled(_ context.Context, id store.AccountID, disabled bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry, ok := d.entries[id]
	if !ok {
		return store.ErrNoAccount
	}
	entry.Disabled = disabled
	d.entries[id] = entry
	return nil
}

func (d *directory) List(context.Context) ([]store.DirectoryEntry, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return slices.Collect(maps.Values(d.entries)), nil
}

type metaStore struct {
	mu  sync.Mutex
	dbs map[store.AccountID]*metaDB
}

func (s *metaStore) Open(_ context.Context, id store.AccountID) (store.MetaDB, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, ok := s.dbs[id]
	if !ok {
		db = &metaDB{data: data{
			mailboxes: make(map[store.MailboxID]store.MailboxRecord),
			emails:    make(map[store.EmailID]store.EmailRecord),
			threads:   make(map[store.ThreadID][]store.EmailID),
		}}
		s.dbs[id] = db
	}
	return db, nil
}

// metaDB guards data. A transaction holds the lock until it ends.
type metaDB struct {
	mu   sync.RWMutex
	data data
}

func (db *metaDB) Update(_ context.Context, fn func(tx store.MetaTx) error) (err error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	t := &tx{data: &db.data}
	committed := false
	defer func() { // also if fn panics
		if !committed {
			for _, undo := range slices.Backward(t.undo) {
				undo()
			}
		}
	}()
	if err := fn(t); err != nil {
		return err
	}
	committed = true
	return nil
}

func (db *metaDB) Account(ctx context.Context) (store.AccountRecord, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.data.Account(ctx)
}

func (db *metaDB) Mailboxes(ctx context.Context) ([]store.MailboxRecord, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.data.Mailboxes(ctx)
}

func (db *metaDB) Emails(ctx context.Context, ids []store.EmailID) ([]store.EmailRecord, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.data.Emails(ctx, ids)
}

func (db *metaDB) Index(ctx context.Context, id store.MailboxID) ([]store.IndexEntry, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.data.Index(ctx, id)
}

func (db *metaDB) List(ctx context.Context, id store.MailboxID) ([]store.Email, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.data.List(ctx, id)
}

func (db *metaDB) EmailsInThreads(ctx context.Context, ids []store.ThreadID) ([]store.EmailRecord, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.data.EmailsInThreads(ctx, ids)
}

func (db *metaDB) EmailsByThreadKey(ctx context.Context, keys []string) ([]store.EmailRecord, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.data.EmailsByThreadKey(ctx, keys)
}

func (db *metaDB) EmailsByDeliveryKey(ctx context.Context, key string) ([]store.EmailRecord, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.data.EmailsByDeliveryKey(ctx, key)
}

func (db *metaDB) EmailsByBlob(ctx context.Context, ids []store.BlobID) ([]store.EmailRecord, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.data.EmailsByBlob(ctx, ids)
}

func (db *metaDB) EmailsChangedAfter(ctx context.Context, since store.ModSeq, limit int) ([]store.EmailRecord, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.data.EmailsChangedAfter(ctx, since, limit)
}

func (db *metaDB) EmailsDestroyedBefore(ctx context.Context, t time.Time) ([]store.EmailRecord, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.data.EmailsDestroyedBefore(ctx, t)
}

// data is the content of one account. It implements store.MetaReader without
// locks. Most queries look at every email, which is fast enough in memory.
type data struct {
	account   store.AccountRecord
	mailboxes map[store.MailboxID]store.MailboxRecord
	emails    map[store.EmailID]store.EmailRecord
	// threads has the emails of each thread, including destroyed ones. Every write
	// to an email needs them.
	threads map[store.ThreadID][]store.EmailID
}

func (d *data) Account(context.Context) (store.AccountRecord, error) { return d.account, nil }

func (d *data) Mailboxes(context.Context) ([]store.MailboxRecord, error) {
	var mailboxes []store.MailboxRecord
	for _, m := range d.mailboxes {
		mailboxes = append(mailboxes, m)
	}
	slices.SortFunc(mailboxes, func(a, b store.MailboxRecord) int { return cmp.Compare(a.Created, b.Created) })
	return mailboxes, nil
}

func (d *data) Emails(_ context.Context, ids []store.EmailID) ([]store.EmailRecord, error) {
	var emails []store.EmailRecord
	for _, id := range ids {
		if email, ok := d.emails[id]; ok {
			emails = append(emails, email)
		}
	}
	return emails, nil
}

func (d *data) Index(_ context.Context, id store.MailboxID) ([]store.IndexEntry, error) {
	var entries []store.IndexEntry
	for _, email := range d.emails {
		for _, p := range email.Placements {
			if p.Mailbox == id {
				entries = append(entries, store.IndexEntry{
					UID:        p.UID,
					ID:         email.ID,
					Keywords:   email.Keywords,
					Deleted:    p.Deleted,
					Size:       email.Size,
					ReceivedAt: email.ReceivedAt,
					Changed:    email.Changed,
				})
			}
		}
	}
	slices.SortFunc(entries, func(a, b store.IndexEntry) int { return cmp.Compare(a.UID, b.UID) })
	return entries, nil
}

func (d *data) List(_ context.Context, id store.MailboxID) ([]store.Email, error) {
	var emails []store.Email
	for _, email := range d.emails {
		if email.DestroyedAt.IsZero() && (id == "" ||
			slices.ContainsFunc(email.Placements, func(p store.Placement) bool { return p.Mailbox == id })) {
			email.Envelope, email.Content.Preview = store.Envelope{}, ""
			emails = append(emails, email.Email)
		}
	}
	return emails, nil
}

func (d *data) EmailsInThreads(ctx context.Context, ids []store.ThreadID) ([]store.EmailRecord, error) {
	var inThreads []store.EmailID
	for _, id := range ids {
		inThreads = append(inThreads, d.threads[id]...)
	}
	emails, err := d.Emails(ctx, inThreads)
	return slices.DeleteFunc(emails, func(e store.EmailRecord) bool { return !e.DestroyedAt.IsZero() }), err
}

func (d *data) EmailsByThreadKey(_ context.Context, keys []string) ([]store.EmailRecord, error) {
	return d.filter(func(e *store.EmailRecord) bool {
		return slices.ContainsFunc(e.ThreadKeys, func(key string) bool { return slices.Contains(keys, key) })
	}), nil
}

func (d *data) EmailsByDeliveryKey(_ context.Context, key string) ([]store.EmailRecord, error) {
	return d.filter(func(e *store.EmailRecord) bool { return e.DeliveryKey == key }), nil
}

func (d *data) EmailsByBlob(_ context.Context, ids []store.BlobID) ([]store.EmailRecord, error) {
	return d.filter(func(e *store.EmailRecord) bool { return e.Blob != "" && slices.Contains(ids, e.Blob) }), nil
}

func (d *data) EmailsChangedAfter(_ context.Context, since store.ModSeq, limit int) ([]store.EmailRecord, error) {
	emails := d.filter(func(e *store.EmailRecord) bool { return e.Changed > since })
	slices.SortFunc(emails, func(a, b store.EmailRecord) int { return cmp.Compare(a.Changed, b.Changed) })
	return emails[:min(limit, len(emails))], nil
}

func (d *data) EmailsDestroyedBefore(_ context.Context, t time.Time) ([]store.EmailRecord, error) {
	return d.filter(func(e *store.EmailRecord) bool { return !e.DestroyedAt.IsZero() && e.DestroyedAt.Before(t) }), nil
}

func (d *data) filter(match func(*store.EmailRecord) bool) []store.EmailRecord {
	var emails []store.EmailRecord
	for _, email := range d.emails {
		if match(&email) {
			emails = append(emails, email)
		}
	}
	return emails
}

// tx writes to the data directly, and remembers how to undo it.
type tx struct {
	*data
	undo []func()
}

func (t *tx) PutAccount(_ context.Context, account store.AccountRecord) error {
	old := t.account
	t.undo = append(t.undo, func() { t.account = old })
	t.account = account
	return nil
}

func (t *tx) PutMailbox(_ context.Context, m store.MailboxRecord) error {
	t.undo = append(t.undo, restore(t.mailboxes, m.ID))
	t.mailboxes[m.ID] = m
	return nil
}

func (t *tx) DeleteMailbox(_ context.Context, id store.MailboxID) error {
	t.undo = append(t.undo, restore(t.mailboxes, id))
	delete(t.mailboxes, id)
	return nil
}

func (t *tx) PutEmail(_ context.Context, email store.EmailRecord) error {
	if _, ok := t.emails[email.ID]; !ok {
		t.undo = append(t.undo, restore(t.threads, email.Thread))
		// Clip, so that this never writes to a slice that undo would restore.
		t.threads[email.Thread] = append(slices.Clip(t.threads[email.Thread]), email.ID)
	}
	t.undo = append(t.undo, restore(t.emails, email.ID))
	t.emails[email.ID] = email
	return nil
}

func (t *tx) DeleteEmail(_ context.Context, id store.EmailID) error {
	thread := t.emails[id].Thread
	t.undo = append(t.undo, restore(t.emails, id), restore(t.threads, thread))
	delete(t.emails, id)
	rest := slices.DeleteFunc(slices.Clone(t.threads[thread]), func(other store.EmailID) bool { return other == id })
	if t.threads[thread] = rest; len(rest) == 0 {
		delete(t.threads, thread)
	}
	return nil
}

// restore returns a function that gives a key the value it has now.
func restore[K comparable, V any](m map[K]V, key K) func() {
	old, ok := m[key]
	return func() {
		if ok {
			m[key] = old
		} else {
			delete(m, key)
		}
	}
}

type blob struct {
	data       []byte
	modifiedAt time.Time
}

type blobStore struct {
	mu    sync.RWMutex
	blobs map[string]blob
}

func (s *blobStore) Put(_ context.Context, key string, r io.Reader, size int64) error {
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blobs[key] = blob{data, time.Now()}
	return nil
}

func (s *blobStore) Get(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	blob, ok := s.blobs[key]
	if !ok {
		return nil, store.ErrNoBlob
	}
	if length < 0 {
		length = int64(len(blob.data)) - offset
	}
	return io.NopCloser(io.NewSectionReader(bytes.NewReader(blob.data), offset, length)), nil
}

func (s *blobStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.blobs, key)
	return nil
}

func (s *blobStore) List(_ context.Context, prefix string) iter.Seq2[store.BlobInfo, error] {
	return func(yield func(store.BlobInfo, error) bool) {
		// Don't hold the lock while the caller works.
		var infos []store.BlobInfo
		s.mu.RLock()
		for key, blob := range s.blobs {
			if strings.HasPrefix(key, prefix) {
				infos = append(infos, store.BlobInfo{Key: key, ModifiedAt: blob.modifiedAt})
			}
		}
		s.mu.RUnlock()
		for _, info := range infos {
			if !yield(info, nil) {
				return
			}
		}
	}
}
