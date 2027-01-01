package store

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"regexp"
	"slices"
	"sync"
	"time"
)

// Account is one user's mail. It can't reach any other account.
//
// When a write returns, every later read sees it. Reads that return a State also
// return everything up to it, and possibly some later changes.
type Account struct {
	id    AccountID
	db    MetaDB
	blobs BlobStore
	quota int64
	now   func() time.Time

	mu       sync.Mutex
	watchers map[chan struct{}]struct{}
}

// State returns the current version of the account.
func (a *Account) State(ctx context.Context) (State, error) {
	record, err := a.db.Account(ctx)
	return record.state(), err
}

func (r AccountRecord) state() State { return State{History: r.History, ModSeq: r.ModSeq} }

// Watch returns a channel that receives a value after the account changes.
// Changes that happen before the value is read are merged into one. Call stop
// when done.
func (a *Account) Watch() (changed <-chan struct{}, stop func()) {
	ch := make(chan struct{}, 1)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.watchers[ch] = struct{}{}
	return ch, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.watchers, ch)
	}
}

func (a *Account) notify() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for ch := range a.watchers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Mailboxes returns all mailboxes.
func (a *Account) Mailboxes(ctx context.Context) ([]Mailbox, State, error) {
	state, err := a.State(ctx)
	if err != nil {
		return nil, State{}, err
	}
	records, err := a.db.Mailboxes(ctx)
	if err != nil {
		return nil, State{}, err
	}
	var mailboxes []Mailbox
	for _, record := range records {
		if record.DestroyedAt.IsZero() {
			mailboxes = append(mailboxes, record.Mailbox)
		}
	}
	return mailboxes, state, nil
}

// Emails returns emails in the order of ids, without those that don't exist.
func (a *Account) Emails(ctx context.Context, ids []EmailID) ([]Email, State, error) {
	state, err := a.State(ctx)
	if err != nil {
		return nil, State{}, err
	}
	records, err := a.db.Emails(ctx, ids)
	if err != nil {
		return nil, State{}, err
	}
	byID := make(map[EmailID]Email, len(records))
	for _, record := range records {
		if record.DestroyedAt.IsZero() {
			byID[record.ID] = record.Email
		}
	}
	emails := make([]Email, 0, len(byID))
	for _, id := range ids {
		if email, ok := byID[id]; ok {
			emails = append(emails, email)
		}
	}
	return emails, state, nil
}

// List returns the emails in a mailbox, or all of them if the ID is empty, in any
// order. Their Envelope and Content.Preview are empty.
func (a *Account) List(ctx context.Context, id MailboxID) ([]Email, State, error) {
	state, err := a.State(ctx)
	if err != nil {
		return nil, State{}, err
	}
	emails, err := a.db.List(ctx, id)
	return emails, state, err
}

// Threads returns the emails of each thread that exists, oldest first. Like JMAP, it
// leaves out emails whose placements are all marked \Deleted.
func (a *Account) Threads(ctx context.Context, ids []ThreadID) (map[ThreadID][]EmailID, State, error) {
	state, err := a.State(ctx)
	if err != nil {
		return nil, State{}, err
	}
	records, err := a.db.EmailsInThreads(ctx, ids)
	if err != nil {
		return nil, State{}, err
	}
	records = slices.DeleteFunc(records, func(r EmailRecord) bool { return len(r.Shown()) == 0 })
	slices.SortFunc(records, func(a, b EmailRecord) int {
		return cmp.Or(a.ReceivedAt.Compare(b.ReceivedAt), cmp.Compare(a.Created, b.Created))
	})
	threads := make(map[ThreadID][]EmailID)
	for _, r := range records {
		threads[r.Thread] = append(threads[r.Thread], r.ID)
	}
	return threads, state, nil
}

// Index returns every email in a mailbox, in UID order.
func (a *Account) Index(ctx context.Context, id MailboxID) ([]IndexEntry, State, error) {
	mailboxes, state, err := a.Mailboxes(ctx)
	if err != nil {
		return nil, State{}, err
	}
	if !slices.ContainsFunc(mailboxes, func(m Mailbox) bool { return m.ID == id }) {
		return nil, State{}, ErrNoMailbox
	}
	entries, err := a.db.Index(ctx, id)
	return entries, state, err
}

// Raw returns the exact message that was stored. Reading it fails if any of it
// is missing. It works for at least a day after an email is destroyed, because
// IMAP clients can still ask for one that they haven't been told about.
func (a *Account) Raw(ctx context.Context, id EmailID) (io.ReadCloser, error) {
	records, err := a.db.Emails(ctx, []EmailID{id})
	if err != nil {
		return nil, err
	}
	if len(records) == 0 || records[0].Blob == "" {
		return nil, ErrNoEmail
	}
	r, err := a.blobs.Get(ctx, a.blobKey(records[0].Blob), 0, -1)
	if err != nil {
		return nil, err
	}
	return &exactReader{r, records[0].Size}, nil
}

// Blob reads a raw message or an upload, or returns ErrNoBlob.
func (a *Account) Blob(ctx context.Context, id BlobID) (io.ReadCloser, error) {
	// The ID comes from a client, and must not lead to another account.
	if !blobID.MatchString(string(id)) {
		return nil, ErrNoBlob
	}
	return a.blobs.Get(ctx, a.blobKey(id), 0, -1)
}

var blobID = regexp.MustCompile(`^b[0-9a-z]{26}$`)

// Upload keeps data for about a day. To keep it longer, make it part of an email,
// which gets a blob of its own.
func (a *Account) Upload(ctx context.Context, data []byte) (BlobID, error) {
	id := BlobID(newID("b"))
	return id, a.blobs.Put(ctx, a.blobKey(id), bytes.NewReader(data), int64(len(data)))
}

func (a *Account) blobKey(id BlobID) string { return string(a.id) + "/" + string(id) }

// exactReader fails if the stream ends before left bytes have been read, or goes
// on after them.
type exactReader struct {
	io.ReadCloser
	left int64
}

func (r *exactReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.left -= int64(n)
	if r.left < 0 || err == io.EOF && r.left > 0 {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}
