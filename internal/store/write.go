package store

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

const (
	// updateBatch is how many emails to change in one transaction. Others who
	// want to write to the account wait for it.
	updateBatch = 100
	// repeatWindow is how long a repeated delivery is recognised.
	repeatWindow = 7 * 24 * time.Hour
)

// txn is a transaction on an account. It numbers the changes, and keeps the
// counters right.
type txn struct {
	tx        MetaTx
	now       time.Time
	account   AccountRecord
	mailboxes []*MailboxRecord   // including the destroyed ones
	changed   map[MailboxID]bool // the mailboxes to save at the end
}

// write runs fn in a transaction, and tells the watchers if it changed anything.
// fn may run more than once, so it must reset any results it leaves outside.
func (a *Account) write(ctx context.Context, fn func(t *txn) error) error {
	var changed bool
	err := a.db.Update(ctx, func(tx MetaTx) error {
		before, err := tx.Account(ctx)
		if err != nil {
			return err
		}
		records, err := tx.Mailboxes(ctx)
		if err != nil {
			return err
		}
		t := &txn{tx: tx, now: a.now(), account: before, changed: make(map[MailboxID]bool)}
		for i := range records {
			t.mailboxes = append(t.mailboxes, &records[i])
		}
		if err := fn(t); err != nil {
			return err
		}
		for _, m := range t.mailboxes {
			if t.changed[m.ID] {
				m.Changed = t.next()
				if err := tx.PutMailbox(ctx, *m); err != nil {
					return err
				}
			}
		}
		changed = t.account.ModSeq != before.ModSeq
		if t.account == before {
			return nil
		}
		return tx.PutAccount(ctx, t.account)
	})
	if err == nil && changed {
		a.notify()
	}
	return err
}

// next returns the number for one more change.
func (t *txn) next() ModSeq {
	t.account.ModSeq++
	return t.account.ModSeq
}

// mailbox returns a mailbox that exists, or nil.
func (t *txn) mailbox(id MailboxID) *MailboxRecord {
	for _, m := range t.mailboxes {
		if m.ID == id && m.DestroyedAt.IsZero() {
			return m
		}
	}
	return nil
}

// place returns a new placement in a mailbox.
func (t *txn) place(m *MailboxRecord) Placement {
	p := Placement{Mailbox: m.ID, UID: m.UIDNext}
	m.UIDNext++
	t.changed[m.ID] = true
	return p
}

// putEmail saves an email, and updates the counts of the mailboxes it is or was
// in. old is the zero record if the email is new.
func (t *txn) putEmail(ctx context.Context, old, email EmailRecord) error {
	thread, err := t.tx.EmailsInThread(ctx, email.Thread)
	if err != nil {
		return err
	}
	thread = slices.DeleteFunc(thread, func(other EmailRecord) bool { return other.ID == email.ID })
	for _, m := range t.mailboxes {
		before := countThread(m.ID, append(thread, old))
		after := countThread(m.ID, append(thread, email))
		if before != after {
			m.Counts = m.Counts.plus(before, -1).plus(after, 1)
			t.changed[m.ID] = true
		}
	}

	email.Changed = t.next()
	if email.Created == 0 {
		email.Created = email.Changed
	}
	return t.tx.PutEmail(ctx, email)
}

// countThread returns what the emails of one thread add to a mailbox's counts.
func countThread(id MailboxID, emails []EmailRecord) MailboxCounts {
	var c MailboxCounts
	for _, email := range emails {
		if !slices.ContainsFunc(email.Placements, func(p Placement) bool { return p.Mailbox == id }) {
			continue
		}
		c.Emails++
		c.Threads = 1
		if !slices.Contains(email.Keywords, Seen) && !slices.Contains(email.Keywords, Draft) {
			c.UnreadEmails++
			c.UnreadThreads = 1
		}
	}
	return c
}

// Delivery is a message that arrived for the account.
type Delivery struct {
	Sender  string // the envelope sender, empty for a bounce
	Trace   []byte // header fields to add on top
	Message []byte // as it was sent
}

var errRepeated = errors.New("delivered before")

// Deliver files a message in the INBOX. It returns ErrAccountFull if there is no
// room.
//
// If the sender delivers the same message again within 7 days, Deliver returns
// the email that is already there, which may have been destroyed since. A message
// without a Message-ID is never taken for a repeat, because scripts send
// identical ones on purpose.
func (a *Account) Deliver(ctx context.Context, d Delivery) (Email, error) {
	envelope := parseEnvelope(d.Message)
	raw := slices.Concat(d.Trace, d.Message)
	email := a.newEmail(envelope, raw)
	if len(envelope.MessageID) > 0 {
		email.DeliveryKey = hash(d.Sender, string(d.Message))
	}
	var repeated Email
	added, err := a.add(ctx, email, raw, false, func(t *txn) (*MailboxRecord, error) {
		if email.DeliveryKey != "" {
			earlier, err := t.tx.EmailsByDeliveryKey(ctx, email.DeliveryKey)
			if err != nil {
				return nil, err
			}
			for _, e := range earlier {
				if email.ReceivedAt.Sub(e.ReceivedAt) < repeatWindow {
					repeated = e.Email
					return nil, errRepeated
				}
			}
		}
		i := slices.IndexFunc(t.mailboxes, func(m *MailboxRecord) bool { return m.Role == Inbox })
		if i < 0 {
			return nil, ErrNoMailbox
		}
		return t.mailboxes[i], nil
	})
	if errors.Is(err, errRepeated) {
		return repeated, nil
	}
	return added, err
}

// NewEmail is a message that the user adds, such as a draft or a copy of a sent
// one.
type NewEmail struct {
	Mailbox    MailboxID
	Message    []byte
	ReceivedAt time.Time // zero for now
	Keywords   []Keyword
	Deleted    bool // IMAP's \Deleted
}

// Add files a message in a mailbox, exactly as it is. It returns ErrNoMailbox, or
// ErrAccountFull if there is no room. Adding the same message again makes another
// email.
func (a *Account) Add(ctx context.Context, n NewEmail) (Email, error) {
	email := a.newEmail(parseEnvelope(n.Message), n.Message)
	email.Keywords = EmailUpdate{AddKeywords: n.Keywords}.keywords(nil)
	if !n.ReceivedAt.IsZero() {
		email.ReceivedAt = n.ReceivedAt.UTC().Truncate(time.Millisecond)
	}
	return a.add(ctx, email, n.Message, n.Deleted, func(t *txn) (*MailboxRecord, error) {
		if m := t.mailbox(n.Mailbox); m != nil {
			return m, nil
		}
		return nil, ErrNoMailbox
	})
}

// newEmail returns the record of a raw message that arrives now. It is in no
// mailbox yet.
func (a *Account) newEmail(envelope Envelope, raw []byte) EmailRecord {
	return EmailRecord{
		Email: Email{
			ID:         EmailID(newID("m")),
			Blob:       BlobID(newID("b")),
			Size:       int64(len(raw)),
			ReceivedAt: a.now(),
			Envelope:   envelope.limit(),
		},
		ThreadKeys:    threadKeys(envelope),
		ThreadSubject: threadSubject(envelope.Subject),
	}
}

// add saves a new email in the mailbox that target returns, marked \Deleted or
// not. If target fails, nothing is saved.
func (a *Account) add(ctx context.Context, base EmailRecord, raw []byte, deleted bool, target func(t *txn) (*MailboxRecord, error)) (Email, error) {
	// The raw message goes first, so that no email ever lacks one.
	key := a.blobKey(base.Blob)
	if err := a.blobs.Put(ctx, key, bytes.NewReader(raw), base.Size); err != nil {
		return Email{}, err
	}
	var result Email
	err := a.write(ctx, func(t *txn) error {
		m, err := target(t)
		if err != nil {
			return err
		}
		if t.account.UsedBytes+base.Size > a.quota {
			return ErrAccountFull
		}
		email := base
		if email.Thread, err = t.findThread(ctx, email); err != nil {
			return err
		}
		t.account.UsedBytes += email.Size
		placement := t.place(m)
		placement.Deleted = deleted
		email.Placements = []Placement{placement}
		if err := t.putEmail(ctx, EmailRecord{}, email); err != nil {
			return err
		}
		// These are the numbers that putEmail has just given out.
		email.Created, email.Changed = t.account.ModSeq, t.account.ModSeq
		result = email.Email
		return nil
	})
	if err != nil {
		if errors.Is(err, errRepeated) || errors.Is(err, ErrAccountFull) || errors.Is(err, ErrNoMailbox) {
			// Nothing refers to the raw message. If deleting it fails, it only wastes
			// space.
			_ = a.blobs.Delete(ctx, key)
		}
		return Email{}, err
	}
	return result, nil
}

// findThread returns the thread of the oldest email that shares a message ID and
// the subject with a new one, or a new thread.
func (t *txn) findThread(ctx context.Context, email EmailRecord) (ThreadID, error) {
	related, err := t.tx.EmailsByThreadKey(ctx, email.ThreadKeys)
	if err != nil {
		return "", err
	}
	related = slices.DeleteFunc(related, func(e EmailRecord) bool { return e.ThreadSubject != email.ThreadSubject })
	if len(related) == 0 {
		return ThreadID(newID("t")), nil
	}
	return slices.MinFunc(related, func(a, b EmailRecord) int { return cmp.Compare(a.Created, b.Created) }).Thread, nil
}

// EmailUpdate describes a change to one email.
type EmailUpdate struct {
	ID EmailID
	// IfUnchangedSince makes the update fail with ErrChanged if the email has a
	// later change. 0 is no condition.
	IfUnchangedSince ModSeq
	// IfPlaced makes the update fail with ErrNoEmail unless the email is in this
	// mailbox under this UID. An IMAP client knows the email only by that, and
	// someone else may have moved it since. Deleted is ignored, and the zero value
	// is no condition.
	IfPlaced Placement

	SetKeywords    *[]Keyword // replaces all of them, before the next two
	RemoveKeywords []Keyword
	AddKeywords    []Keyword

	// An email that is removed from its last mailbox is destroyed, unless it is
	// added to another one. Adding it to a mailbox that it is in changes nothing,
	// even if it is also to be removed from there.
	RemoveFrom []MailboxID
	AddTo      []MailboxID
	// SetDeleted sets or clears \Deleted in the mailboxes that the email is in
	// after the change.
	SetDeleted map[MailboxID]bool
}

// Result is the outcome for one email.
type Result struct {
	Email Email // as it is now, if Err is nil
	Err   error
}

// Update changes emails and returns a result for each, in order. Each email
// changes completely or not at all. Update also returns an error if it had to
// stop. Emails that have no result yet then have that error too.
func (a *Account) Update(ctx context.Context, updates []EmailUpdate) ([]Result, error) {
	results := make([]Result, len(updates))
	for start := 0; start < len(updates); start += updateBatch {
		batch := updates[start:min(start+updateBatch, len(updates))]
		err := a.write(ctx, func(t *txn) error {
			for i, u := range batch {
				email, err := t.update(ctx, u)
				if err != nil && !isRefusal(err) {
					return err
				}
				results[start+i] = Result{email, err}
			}
			return nil
		})
		if err != nil {
			for i := start; i < len(results); i++ {
				results[i] = Result{Err: err}
			}
			return results, err
		}
	}
	return results, nil
}

// isRefusal reports whether an error is about one email, and not a sign that the
// database has a problem.
func isRefusal(err error) bool {
	return errors.Is(err, ErrNoEmail) || errors.Is(err, ErrNoMailbox) || errors.Is(err, ErrChanged)
}

// update writes nothing if it returns a refusal.
func (t *txn) update(ctx context.Context, u EmailUpdate) (Email, error) {
	old, err := t.email(ctx, u.ID)
	if err != nil {
		return Email{}, err
	}
	if u.IfUnchangedSince != 0 && old.Changed > u.IfUnchangedSince {
		return Email{}, ErrChanged
	}
	if u.IfPlaced.Mailbox != "" && !slices.ContainsFunc(old.Placements, func(p Placement) bool {
		return p.Mailbox == u.IfPlaced.Mailbox && p.UID == u.IfPlaced.UID
	}) {
		return Email{}, ErrNoEmail
	}
	for _, id := range u.AddTo {
		if t.mailbox(id) == nil {
			return Email{}, ErrNoMailbox
		}
	}

	email := old
	email.Keywords = u.keywords(old.Keywords)
	email.Placements = nil
	for _, p := range old.Placements {
		if slices.Contains(u.RemoveFrom, p.Mailbox) && !slices.Contains(u.AddTo, p.Mailbox) {
			continue
		}
		email.Placements = append(email.Placements, p)
	}
	for _, id := range u.AddTo {
		if !slices.ContainsFunc(email.Placements, func(p Placement) bool { return p.Mailbox == id }) {
			email.Placements = append(email.Placements, t.place(t.mailbox(id)))
		}
	}
	for i, p := range email.Placements {
		if deleted, ok := u.SetDeleted[p.Mailbox]; ok {
			email.Placements[i].Deleted = deleted
		}
	}

	if slices.Equal(email.Keywords, old.Keywords) && slices.Equal(email.Placements, old.Placements) {
		return old.Email, nil
	}
	if len(email.Placements) == 0 {
		return Email{}, t.destroy(ctx, old)
	}
	err = t.putEmail(ctx, old, email)
	email.Changed = t.account.ModSeq // which putEmail has just given out
	return email.Email, err
}

// keywords returns the new keywords in a slice of its own.
func (u EmailUpdate) keywords(old []Keyword) []Keyword {
	if u.SetKeywords != nil {
		old = *u.SetKeywords
	}
	lower := func(k Keyword) Keyword { return Keyword(strings.ToLower(string(k))) }
	remove := make(map[Keyword]bool)
	for _, k := range u.RemoveKeywords {
		remove[lower(k)] = true
	}
	var keywords []Keyword
	for _, k := range old {
		if !remove[lower(k)] {
			keywords = append(keywords, lower(k))
		}
	}
	for _, k := range u.AddKeywords {
		keywords = append(keywords, lower(k))
	}
	slices.Sort(keywords)
	return slices.Compact(keywords)
}

// email returns an email that exists, or ErrNoEmail.
func (t *txn) email(ctx context.Context, id EmailID) (EmailRecord, error) {
	records, err := t.tx.Emails(ctx, []EmailID{id})
	if err != nil {
		return EmailRecord{}, err
	}
	if len(records) == 0 || !records[0].DestroyedAt.IsZero() {
		return EmailRecord{}, ErrNoEmail
	}
	return records[0], nil
}

// destroy leaves only a marker of an email, so that clients can learn that it is
// gone. CleanUp deletes the raw message later.
func (t *txn) destroy(ctx context.Context, old EmailRecord) error {
	t.account.UsedBytes -= old.Size
	return t.putEmail(ctx, old, EmailRecord{
		Email: Email{
			ID:         old.ID,
			Blob:       old.Blob,
			Thread:     old.Thread,
			Size:       old.Size,
			ReceivedAt: old.ReceivedAt,
			Created:    old.Created,
		},
		DeliveryKey: old.DeliveryKey,
		DestroyedAt: t.now,
	})
}

// Expunge takes the emails that are marked \Deleted in a mailbox out of it, if
// their ID is given. It skips an email whose mark was cleared in the meantime.
func (a *Account) Expunge(ctx context.Context, from MailboxID, ids []EmailID) error {
	for batch := range slices.Chunk(ids, updateBatch) {
		err := a.write(ctx, func(t *txn) error {
			for _, id := range batch {
				email, err := t.email(ctx, id)
				if errors.Is(err, ErrNoEmail) {
					continue
				} else if err != nil {
					return err
				}
				if !slices.ContainsFunc(email.Placements, func(p Placement) bool { return p.Mailbox == from && p.Deleted }) {
					continue
				}
				if _, err := t.update(ctx, EmailUpdate{ID: id, RemoveFrom: []MailboxID{from}}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
