package store

import (
	"context"
	"io"
	"iter"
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
	// FindLogin returns the account of a login, or ErrNoAccount.
	FindLogin(ctx context.Context, login Login) (DirectoryEntry, error)
	// Address returns the address of an account, or ErrNoAccount.
	Address(ctx context.Context, id AccountID) (string, error)
	// Add saves a new account and its address. It returns ErrConflict, and saves
	// nothing, if the address or the login belongs to another account.
	Add(ctx context.Context, address string, entry DirectoryEntry) error
	// Link sets the login of an account that has none. It returns ErrConflict if
	// it has another one, or if the login belongs to another account.
	Link(ctx context.Context, id AccountID, login Login) error
	// Move gives an account another address instead of the one it has. It returns
	// ErrConflict if the address belongs to another account.
	Move(ctx context.Context, id AccountID, address string) error
	SetDisabled(ctx context.Context, id AccountID, disabled bool) error
	// List returns all accounts, including the disabled ones.
	List(ctx context.Context) ([]DirectoryEntry, error)
}

type DirectoryEntry struct {
	ID        AccountID
	Login     Login     // zero until someone has signed in
	Disabled  bool      // keeps its mail, but nobody can use it
	CreatedAt time.Time // in whole milliseconds, like all times here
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
	// conflicts, Update runs fn again from the start. It must not do that if the
	// transaction may have been committed, such as when the connection broke during
	// the commit. Then it returns an error, although the change may have been made.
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
	// List returns the emails in a mailbox, or all of them if the ID is empty, in any
	// order. It leaves out destroyed emails, and the envelopes and previews.
	List(ctx context.Context, id MailboxID) ([]Email, error)
	// EmailsInThreads returns the emails of some threads, in any order. It leaves out
	// destroyed emails.
	EmailsInThreads(ctx context.Context, ids []ThreadID) ([]EmailRecord, error)
	// EmailsByThreadKey returns the emails with any of the keys.
	EmailsByThreadKey(ctx context.Context, keys []string) ([]EmailRecord, error)
	// EmailsByDeliveryKey includes destroyed emails.
	EmailsByDeliveryKey(ctx context.Context, key string) ([]EmailRecord, error)
	// EmailsByBlob returns the emails that have one of the blobs, including
	// destroyed ones.
	EmailsByBlob(ctx context.Context, ids []BlobID) ([]EmailRecord, error)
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

// BlobStore keeps raw messages and uploads. Blobs never change.
type BlobStore interface {
	Put(ctx context.Context, key string, r io.Reader, size int64) error
	// Get reads length bytes from offset, or to the end if length is -1. It returns
	// ErrNoBlob if there is no such blob.
	Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)
	// Delete succeeds if there is no such blob.
	Delete(ctx context.Context, key string) error
	// List returns the blobs whose keys begin with a prefix. Blobs may be deleted
	// in the meantime.
	List(ctx context.Context, prefix string) iter.Seq2[BlobInfo, error]
}

type BlobInfo struct {
	Key        string
	ModifiedAt time.Time
}
