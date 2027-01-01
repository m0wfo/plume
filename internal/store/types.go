package store

import (
	"crypto/rand"
	"encoding/binary"
	"slices"
	"time"

	"github.com/m0wfo/plume/internal/message"
)

type (
	AccountID string
	MailboxID string
	EmailID   string
	ThreadID  string
	BlobID    string

	// UID numbers an email within one mailbox. A later arrival always has a
	// higher one, and they are never reused.
	UID uint32
	// ModSeq is the number of a change to an account. Every change gets a higher
	// number than all changes before it.
	ModSeq int64
	// Keyword is a label on an email, in lower case.
	Keyword string
)

// Keywords that RFC 8621 defines.
const (
	Seen     Keyword = "$seen"
	Answered Keyword = "$answered"
	Flagged  Keyword = "$flagged"
	Draft    Keyword = "$draft"
)

// Login is one user of an identity provider. Neither part ever changes.
type Login struct{ Issuer, Subject string }

// Mailbox is a folder.
type Mailbox struct {
	ID           MailboxID
	ParentID     MailboxID // empty at the top level
	Name         string
	Role         Role
	SortOrder    uint32
	IsSubscribed bool
	UIDValidity  uint32
	UIDNext      UID // the UID that the next email will get
	Counts       MailboxCounts

	// PropsChanged leaves out changes to UIDNext and Counts.
	Created, PropsChanged, Changed ModSeq
}

// Role says what a mailbox is for. At most one mailbox has each role.
type Role string

// Inbox is the role of the mailbox where mail is delivered. Every account has
// it. It can't be renamed, moved or destroyed.
const Inbox Role = "inbox"

// Roles that tell mail apps which mailbox to use for what. An account doesn't have
// to have them.
const (
	Drafts  Role = "drafts"
	Sent    Role = "sent"
	Archive Role = "archive"
	Junk    Role = "junk"
	Trash   Role = "trash"
)

// MailboxCounts counts a mailbox's emails and threads as JMAP sees them: without
// those that are marked \Deleted there, which Deleted counts. Drafts are never
// unread, and a thread is unread if the mailbox has an unread email of it.
type MailboxCounts struct{ Emails, UnreadEmails, Threads, UnreadThreads, Deleted int64 }

func (c MailboxCounts) plus(d MailboxCounts, sign int64) MailboxCounts {
	return MailboxCounts{
		Emails:        c.Emails + sign*d.Emails,
		UnreadEmails:  c.UnreadEmails + sign*d.UnreadEmails,
		Threads:       c.Threads + sign*d.Threads,
		UnreadThreads: c.UnreadThreads + sign*d.UnreadThreads,
		Deleted:       c.Deleted + sign*d.Deleted,
	}
}

// Placement files an email in a mailbox.
type Placement struct {
	Mailbox MailboxID
	UID     UID
	Deleted bool // IMAP's \Deleted
}

// Email is a stored message. Its ID, blob, thread, size and received time never
// change. Emails share memory with the store, so callers must not modify the
// slices.
type Email struct {
	ID         EmailID
	Blob       BlobID
	Thread     ThreadID
	Size       int64 // of the raw message
	ReceivedAt time.Time
	Placements []Placement // never empty
	Keywords   []Keyword   // sorted
	Envelope   Envelope
	Content    Content

	Created, Changed ModSeq
	// Toggled is the last change that hid the email from JMAP or showed it again. It
	// is 0 if that never happened.
	Toggled ModSeq
}

// Shown returns the placements that JMAP clients see. To them, an email is not in
// a mailbox where it is marked \Deleted, and doesn't exist if it is in no other.
func (e Email) Shown() []Placement {
	deleted := func(p Placement) bool { return p.Deleted }
	if !slices.ContainsFunc(e.Placements, deleted) {
		return e.Placements
	}
	return slices.DeleteFunc(slices.Clone(e.Placements), deleted)
}

// Envelope has the parsed header fields of an email.
type Envelope struct {
	Subject                            string
	SentAt                             time.Time
	From, Sender, ReplyTo, To, CC, BCC []Address
	MessageID, InReplyTo, References   []string // without angle brackets

	// TooLarge means that the other fields are empty, because they would take too
	// much space. They can still be read from the raw message.
	TooLarge bool
}

type Address = message.Address

// Content says what is in a message, for lists.
type Content struct {
	Preview       string // the beginning of the text
	HasAttachment bool
	// Parser is 0 if the email was stored before plume kept these. They can still be
	// read from the raw message.
	Parser int
}

// IndexEntry is what an IMAP session has to know about every email in a mailbox.
type IndexEntry struct {
	UID        UID
	ID         EmailID
	Keywords   []Keyword // sorted, and shared with the store
	Deleted    bool
	Size       int64
	ReceivedAt time.Time
	Changed    ModSeq
}

// State identifies a version of an account.
type State struct {
	// History changes if the account goes back in time, such as when it is
	// restored from a backup.
	History string
	ModSeq  ModSeq
	// Base is set if this is a state partway through a list of changes. It is where
	// the list began, and tells what is new to the client.
	Base ModSeq
}

// newID returns a prefix for the type of object, then a lower-case ULID.
func newID(prefix string) string {
	const alphabet = "0123456789abcdefghjkmnpqrstvwxyz"
	var random [16]byte
	rand.Read(random[:]) // never fails
	high := uint64(time.Now().UnixMilli())<<16 | uint64(binary.BigEndian.Uint16(random[:2]))
	low := binary.BigEndian.Uint64(random[8:])

	var id [26]byte
	for i := len(id) - 1; i >= 0; i-- {
		id[i] = alphabet[low&31]
		low = low>>5 | high<<59
		high >>= 5
	}
	return prefix + string(id[:])
}
