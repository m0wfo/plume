package store

import (
	"context"
	"io"
	"time"
)

// The interfaces below are what a storage backend implements. The rules are in
// this package, so backends stay thin. Records share memory with whoever reads or
// writes them, so nobody may modify their slices.

// Directory is shared by all accounts. It has only what is needed to find an
// account.
type Directory interface {
	// Find returns the account that receives mail at a normalised address, or
	// ErrNoAccount.
	Find(ctx context.Context, address string) (DirectoryEntry, error)
	// Add saves a new account and its address. It returns ErrConflict, and saves
	// nothing, if the address or the login belongs to another account.
	Add(ctx context.Context, address string, entry DirectoryEntry) error
	// Link sets the login of an account that has none. It returns ErrConflict if
	// it has another one, or if the login belongs to another account.
	Link(ctx context.Context, id AccountID, login Login) error
	// List returns the IDs of all accounts.
	List(ctx context.Context) ([]AccountID, error)
}

type DirectoryEntry struct {
	ID        AccountID
	Login     Login // zero until someone has signed in
	CreatedAt time.Time
}

// MetaStore keeps everything about mail except the raw messages, in a separate
// database for each account.
type MetaStore interface {
	Open(ctx context.Context, id AccountID) (MetaDB, error)
}

// MetaDB is the database of one account.
type MetaDB interface {
	MetaReader
	// Update runs fn in a transaction, which is rolled back if fn returns an
	// error. Transactions on one account must take turns. They have to begin by
	// writing to the account's record, so that the database orders them. If one
	// conflicts, Update runs fn again from the start.
	Update(ctx context.Context, fn func(tx MetaTx) error) error
}

// MetaReader reads one account. Outside a transaction, each call may see a later
// version of the account than the one before.
type MetaReader interface {
	// Account returns the zero record if the account is new.
	Account(ctx context.Context) (AccountRecord, error)
	// Mailboxes returns all mailboxes, including the destroyed ones.
	Mailboxes(ctx context.Context) ([]MailboxRecord, error)
	// Emails returns the emails that exist, or did until recently, in any order.
	Emails(ctx context.Context, ids []EmailID) ([]EmailRecord, error)
	// Index returns the emails in a mailbox, in UID order.
	Index(ctx context.Context, id MailboxID) ([]IndexEntry, error)
	// EmailsInThread leaves out destroyed emails.
	EmailsInThread(ctx context.Context, id ThreadID) ([]EmailRecord, error)
	// EmailsByThreadKey returns the emails with any of the keys.
	EmailsByThreadKey(ctx context.Context, keys []string) ([]EmailRecord, error)
	// EmailsByDeliveryKey includes destroyed emails.
	EmailsByDeliveryKey(ctx context.Context, key string) ([]EmailRecord, error)
	// EmailsChangedAfter returns the first emails that changed after a change, in
	// order, including destroyed ones.
	EmailsChangedAfter(ctx context.Context, since ModSeq, limit int) ([]EmailRecord, error)
	// EmailsDestroyedBefore returns emails that were destroyed before a time.
	EmailsDestroyedBefore(ctx context.Context, t time.Time) ([]EmailRecord, error)
}

// MetaTx is a transaction. It reads its own writes.
type MetaTx interface {
	MetaReader
	PutAccount(ctx context.Context, account AccountRecord) error
	PutMailbox(ctx context.Context, mailbox MailboxRecord) error
	PutEmail(ctx context.Context, email EmailRecord) error
	DeleteMailbox(ctx context.Context, id MailboxID) error
	DeleteEmail(ctx context.Context, id EmailID) error
}

// AccountRecord has the counters of an account.
type AccountRecord struct {
	History string // empty if the account is new
	ModSeq  ModSeq // the last change
	// ChangesFloor is the last change that may have been forgotten.
	ChangesFloor    ModSeq
	LastUIDValidity uint32
	UsedBytes       int64
}

// MailboxRecord is a mailbox. Once destroyed, only its ID and changes are left.
type MailboxRecord struct {
	Mailbox
	DestroyedAt time.Time // zero if it exists
}

// EmailRecord is an email. Once destroyed, only its ID, blob, thread, size,
// received time, delivery key and changes are left.
type EmailRecord struct {
	Email
	ThreadKeys    []string // hashes of its message IDs, to find replies
	ThreadSubject string
	DeliveryKey   string    // recognises a repeated delivery, empty if it can't be
	DestroyedAt   time.Time // zero if it exists
}

// BlobStore keeps raw messages. Blobs never change.
type BlobStore interface {
	Put(ctx context.Context, key string, r io.Reader, size int64) error
	// Get reads length bytes from offset, or to the end if length is -1.
	Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)
	// Delete succeeds if there is no such blob.
	Delete(ctx context.Context, key string) error
}
