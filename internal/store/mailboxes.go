package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	ErrMailboxName     = errors.New("invalid mailbox name")
	ErrMailboxExists   = errors.New("a mailbox with this name or role exists")
	ErrMailboxParent   = errors.New("invalid parent mailbox")
	ErrMailboxInbox    = errors.New("the INBOX can't be renamed, moved, destroyed or used for something else")
	ErrMailboxChildren = errors.New("the mailbox contains other mailboxes")
	ErrMailboxEmails   = errors.New("the mailbox contains emails")
)

const (
	inboxName = "INBOX"
	// MaxMailboxName is how long a name can be, in bytes.
	MaxMailboxName = 255
)

// firstMailboxes are the mailboxes of a new account. Without the ones after INBOX,
// each mail app would create its own, under names that others don't recognise.
var firstMailboxes = []NewMailbox{
	{Name: inboxName, Role: Inbox, IsSubscribed: true},
	{Name: "Drafts", Role: Drafts, IsSubscribed: true},
	{Name: "Sent", Role: Sent, IsSubscribed: true},
	{Name: "Archive", Role: Archive, IsSubscribed: true},
	{Name: "Junk", Role: Junk, IsSubscribed: true},
	{Name: "Trash", Role: Trash, IsSubscribed: true},
}

// init creates the counters and the first mailboxes of a new account.
func (a *Account) init(ctx context.Context) error {
	return a.write(ctx, func(t *txn) error {
		if t.account.History != "" {
			return nil
		}
		t.account.History = newID("h")
		for _, n := range firstMailboxes {
			if _, err := t.createMailbox(n); err != nil {
				return err
			}
		}
		return nil
	})
}

// NewMailbox describes a mailbox to create.
type NewMailbox struct {
	Name         string
	ParentID     MailboxID // empty for the top level
	Role         Role
	SortOrder    uint32
	IsSubscribed bool
}

// CreateMailbox creates an empty mailbox. Its UIDVALIDITY is higher than that of
// any mailbox before it.
func (a *Account) CreateMailbox(ctx context.Context, n NewMailbox) (Mailbox, error) {
	var mailbox *MailboxRecord
	err := a.write(ctx, func(t *txn) (err error) {
		mailbox, err = t.createMailbox(n)
		return err
	})
	if err != nil {
		return Mailbox{}, err
	}
	return mailbox.Mailbox, nil // write has filled in the change number
}

func (t *txn) createMailbox(n NewMailbox) (*MailboxRecord, error) {
	m := &MailboxRecord{Mailbox: Mailbox{
		ID:           MailboxID(newID("f")),
		ParentID:     n.ParentID,
		Name:         n.Name,
		Role:         n.Role,
		SortOrder:    n.SortOrder,
		IsSubscribed: n.IsSubscribed,
		UIDNext:      1,
	}}
	if err := t.checkMailbox(m); err != nil {
		return nil, err
	}
	t.account.LastUIDValidity = max(t.account.LastUIDValidity+1, uint32(t.now.Unix()))
	m.UIDValidity = t.account.LastUIDValidity
	m.Created = t.next()
	m.PropsChanged = m.Created
	t.mailboxes = append(t.mailboxes, m)
	t.changed[m.ID] = true
	return m, nil
}

// CheckMailboxName returns ErrMailboxName if no mailbox can have this name.
func CheckMailboxName(name string) error {
	if name == "" || len(name) > MaxMailboxName || !utf8.ValidString(name) ||
		strings.ContainsFunc(name, func(r rune) bool { return r == '/' || unicode.IsControl(r) }) {
		return ErrMailboxName
	}
	return nil
}

// checkMailbox checks a new or changed mailbox against the others.
func (t *txn) checkMailbox(m *MailboxRecord) error {
	if err := CheckMailboxName(m.Name); err != nil {
		return err
	}
	// Walk up to the top level. A path that comes back to m would never end.
	for id := m.ParentID; id != ""; {
		parent := t.mailbox(id)
		if parent == nil || parent.ID == m.ID {
			return ErrMailboxParent
		}
		id = parent.ParentID
	}
	for _, other := range t.mailboxes {
		if other.ID == m.ID || !other.DestroyedAt.IsZero() {
			continue
		}
		// IMAP ignores the case of this one name.
		sameName := other.Name == m.Name || other.Role == Inbox && strings.EqualFold(m.Name, inboxName)
		if sameName && other.ParentID == m.ParentID || m.Role != "" && other.Role == m.Role {
			return ErrMailboxExists
		}
	}
	return nil
}

// MailboxUpdate describes a change to a mailbox. Fields that are nil stay as they
// are.
type MailboxUpdate struct {
	Name         *string
	ParentID     *MailboxID
	Role         *Role
	SortOrder    *uint32
	IsSubscribed *bool
}

// UpdateMailbox changes the properties of a mailbox. Its emails, their UIDs and
// its UIDVALIDITY stay the same.
func (a *Account) UpdateMailbox(ctx context.Context, id MailboxID, u MailboxUpdate) (Mailbox, error) {
	var m *MailboxRecord
	err := a.write(ctx, func(t *txn) error {
		if m = t.mailbox(id); m == nil {
			return ErrNoMailbox
		}
		old := *m
		set(&m.Name, u.Name)
		set(&m.ParentID, u.ParentID)
		set(&m.Role, u.Role)
		set(&m.SortOrder, u.SortOrder)
		set(&m.IsSubscribed, u.IsSubscribed)
		if *m == old {
			return nil
		}
		if old.Role == Inbox && (m.Name != old.Name || m.ParentID != old.ParentID || m.Role != Inbox) {
			return ErrMailboxInbox
		}
		if err := t.checkMailbox(m); err != nil {
			return err
		}
		m.PropsChanged = t.next()
		t.changed[id] = true
		return nil
	})
	if err != nil {
		return Mailbox{}, err
	}
	return m.Mailbox, nil
}

func set[T any](field *T, value *T) {
	if value != nil {
		*field = *value
	}
}

// DestroyMailbox destroys a mailbox that has no children. With removeEmails, it
// first takes all emails out of it, and destroys those that are in no other
// mailbox. Without, it only does that to emails that are marked \Deleted there, and
// returns ErrMailboxEmails if there are others.
func (a *Account) DestroyMailbox(ctx context.Context, id MailboxID, removeEmails bool) error {
	for {
		empty := false // for JMAP
		err := a.write(ctx, func(t *txn) error {
			m := t.mailbox(id)
			switch {
			case m == nil:
				return ErrNoMailbox
			case m.Role == Inbox:
				return ErrMailboxInbox
			case slices.ContainsFunc(t.mailboxes, func(other *MailboxRecord) bool {
				return other.ParentID == id && other.DestroyedAt.IsZero()
			}):
				return ErrMailboxChildren
			case m.Counts.Emails+m.Counts.Deleted > 0:
				empty = m.Counts.Emails == 0
				return ErrMailboxEmails
			}
			*m = MailboxRecord{Mailbox: Mailbox{ID: id, Created: m.Created}, DestroyedAt: t.now}
			t.changed[id] = true
			return nil
		})
		if !removeEmails && !empty || !errors.Is(err, ErrMailboxEmails) {
			return err
		}

		// Do this again if more emails arrive in the meantime.
		entries, err := a.db.Index(ctx, id)
		if err != nil {
			return err
		}
		if !removeEmails {
			ids := make([]EmailID, len(entries))
			for i, entry := range entries {
				ids[i] = entry.ID
			}
			if err := a.Expunge(ctx, id, ids); err != nil {
				return err
			}
			continue
		}
		updates := make([]EmailUpdate, len(entries))
		for i, entry := range entries {
			updates[i] = EmailUpdate{ID: entry.ID, RemoveFrom: []MailboxID{id}}
		}
		if _, err := a.Update(ctx, updates); err != nil {
			return err
		}
	}
}
