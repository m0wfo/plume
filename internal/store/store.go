// Package store keeps mail. It knows nothing about SMTP, IMAP or JMAP, so that
// any of them can sit in front of it. Where the mail is kept is up to a backend.
//
// The model is described in decisions/0000-data-model.md.
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

var (
	ErrNoAccount   = errors.New("no such account")
	ErrNoMailbox   = errors.New("no such mailbox")
	ErrNoEmail     = errors.New("no such email")
	ErrConflict    = errors.New("belongs to another account")
	ErrNotOwner    = errors.New("the account belongs to someone else")
	ErrAccountFull = errors.New("account full")
	// ErrChanged means that an email has changed since the caller last saw it.
	ErrChanged = errors.New("changed in the meantime")
	// ErrStateTooOld means that the changes since a state are no longer known, so
	// the client has to start from scratch.
	ErrStateTooOld = errors.New("state too old")
)

// Backend is where a Store keeps everything.
type Backend struct {
	Directory Directory
	Meta      MetaStore
	Blobs     BlobStore
}

// Store finds accounts.
type Store struct {
	backend Backend
	quota   int64

	mu       sync.Mutex
	accounts map[AccountID]*Account // the open ones
}

// New creates a store. Each account holds at most quota bytes of raw messages.
func New(backend Backend, quota int64) *Store {
	return &Store{backend: backend, quota: quota, accounts: make(map[AccountID]*Account)}
}

// normalize returns the form of an address that the directory uses.
func normalize(address string) string { return strings.ToLower(address) }

// ByAddress returns the account that receives mail at an address, ignoring case,
// or ErrNoAccount.
func (s *Store) ByAddress(ctx context.Context, address string) (AccountID, error) {
	entry, err := s.backend.Directory.Find(ctx, normalize(address))
	return entry.ID, err
}

// AddAccount creates an account with an address and an INBOX, unless the address
// has one already. If a login is given, only that user can sign in to it.
// Repeating it is safe, and completes a call that failed.
func (s *Store) AddAccount(ctx context.Context, address string, login Login) (AccountID, error) {
	address = normalize(address)
	entry, err := s.backend.Directory.Find(ctx, address)
	if errors.Is(err, ErrNoAccount) {
		entry = DirectoryEntry{ID: AccountID(newID("a")), Login: login, CreatedAt: time.Now()}
		err = s.backend.Directory.Add(ctx, address, entry)
	} else if err == nil && login != (Login{}) {
		err = s.backend.Directory.Link(ctx, entry.ID, login)
	}
	if err != nil {
		return "", fmt.Errorf("account %s: %w", address, err)
	}
	account, err := s.Open(ctx, entry.ID)
	if err != nil {
		return "", err
	}
	return entry.ID, account.init(ctx)
}

// SignIn returns the account with an address if it belongs to the login. An
// account that nobody has signed in to goes to the first login whose verified
// email is the address. From then on only the login counts, because a deleted
// user's email can be given to someone else.
//
// Otherwise the error is ErrNoAccount, ErrNotOwner, or ErrConflict if the login
// already has another account.
func (s *Store) SignIn(ctx context.Context, address string, login Login, verifiedEmail string) (AccountID, error) {
	address = normalize(address)
	entry, err := s.backend.Directory.Find(ctx, address)
	if err != nil {
		return "", err
	}
	switch {
	case login.Issuer == "" || login.Subject == "":
		return "", ErrNotOwner
	case entry.Login == login:
		return entry.ID, nil
	case entry.Login != (Login{}) || normalize(verifiedEmail) != address:
		return "", ErrNotOwner
	}
	return entry.ID, s.backend.Directory.Link(ctx, entry.ID, login)
}

// Open returns an account. Everyone in this process shares it, so that they hear
// about each other's changes.
func (s *Store) Open(ctx context.Context, id AccountID) (*Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if account, ok := s.accounts[id]; ok {
		return account, nil
	}
	db, err := s.backend.Meta.Open(ctx, id)
	if err != nil {
		return nil, err
	}
	account := &Account{
		id:       id,
		db:       db,
		blobs:    s.backend.Blobs,
		quota:    s.quota,
		watchers: make(map[chan struct{}]struct{}),
	}
	s.accounts[id] = account
	return account, nil
}
