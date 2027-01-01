// Package store keeps mail. It knows nothing about SMTP, IMAP or JMAP, so that
// any of them can sit in front of it. Where the mail is kept is up to a backend.
//
// The model is described in decisions/0000-data-model.md.
package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	ErrNoAccount   = errors.New("no such account")
	ErrNoMailbox   = errors.New("no such mailbox")
	ErrNoEmail     = errors.New("no such email")
	ErrNoBlob      = errors.New("no such blob")
	ErrConflict    = errors.New("belongs to another account")
	ErrDisabled    = errors.New("account disabled")
	ErrNotOwner    = errors.New("the account belongs to someone else")
	ErrAccountFull = errors.New("account full")
	// ErrChanged means that an email has changed since the caller last saw it.
	ErrChanged = errors.New("changed in the meantime")
	// ErrLastMailbox means that an email would be in no mailbox any more.
	ErrLastMailbox = errors.New("the email has to be in a mailbox")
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
	now     func() time.Time

	mu       sync.Mutex
	accounts map[AccountID]*Account // the open ones
}

// New creates a store. Each account holds at most quota bytes of raw messages.
func New(backend Backend, quota int64) *Store {
	return &Store{backend: backend, quota: quota, now: now, accounts: make(map[AccountID]*Account)}
}

// now leaves out what databases don't keep, so that a time never changes when it
// is read back.
func now() time.Time { return time.Now().UTC().Truncate(time.Millisecond) }

// normalize returns the form of an address that the directory uses.
func normalize(address string) string { return strings.ToLower(address) }

// ByAddress returns the account that receives mail at an address, ignoring case,
// ErrNoAccount or ErrDisabled.
func (s *Store) ByAddress(ctx context.Context, address string) (AccountID, error) {
	entry, err := s.backend.Directory.Find(ctx, normalize(address))
	if err == nil && entry.Disabled {
		return "", ErrDisabled
	}
	return entry.ID, err
}

// Address returns the address of an account, in lower case.
func (s *Store) Address(ctx context.Context, id AccountID) (string, error) {
	return s.backend.Directory.Address(ctx, id)
}

// User is someone who should have an account.
type User struct {
	Address string
	Login   Login // zero if it isn't known yet
}

// SetUsers makes these the only users. It creates the accounts that are missing,
// as AddAccount does, and disables those of everyone else, without deleting any
// mail. It enables them again if the user comes back.
func (s *Store) SetUsers(ctx context.Context, users []User) error {
	// Start with the known logins. They may have a new address, and someone else
	// their old one.
	var known, unknown []User
	for _, u := range users {
		if u.Login != (Login{}) {
			known = append(known, u)
		} else {
			unknown = append(unknown, u)
		}
	}
	listed := make(map[AccountID]bool)
	for _, u := range slices.Concat(known, unknown) {
		id, err := s.AddAccount(ctx, u.Address, u.Login)
		if err != nil {
			return err
		}
		listed[id] = true
	}
	entries, err := s.backend.Directory.List(ctx)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Disabled == listed[entry.ID] {
			if err := s.backend.Directory.SetDisabled(ctx, entry.ID, !listed[entry.ID]); err != nil {
				return err
			}
		}
	}
	return nil
}

// AddAccount creates an account with an address and its first mailboxes, unless
// the address has one already. If a login is given, only that user can sign in to
// it, and if the login has an account with another address, that one gets the new
// address. Repeating it is safe, and completes a call that failed.
func (s *Store) AddAccount(ctx context.Context, address string, login Login) (AccountID, error) {
	address = normalize(address)
	entry, err := s.addEntry(ctx, address, login)
	if errors.Is(err, ErrConflict) {
		// Another process may have added the same account just now.
		entry, err = s.addEntry(ctx, address, login)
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

func (s *Store) addEntry(ctx context.Context, address string, login Login) (DirectoryEntry, error) {
	directory := s.backend.Directory
	entry, err := directory.Find(ctx, address)
	if !errors.Is(err, ErrNoAccount) {
		if err == nil && login != (Login{}) {
			err = directory.Link(ctx, entry.ID, login)
		}
		return entry, err
	}
	if login != (Login{}) {
		entry, err = directory.FindLogin(ctx, login)
		if !errors.Is(err, ErrNoAccount) {
			if err == nil {
				err = directory.Move(ctx, entry.ID, address)
			}
			return entry, err
		}
	}
	entry = DirectoryEntry{ID: AccountID(newID("a")), Login: login, CreatedAt: s.now()}
	return entry, directory.Add(ctx, address, entry)
}

// SignIn returns the account with an address if it belongs to the login. An
// account that nobody has signed in to goes to the first login whose verified
// email is the address. From then on only the login counts, because a deleted
// user's email can be given to someone else.
//
// Otherwise the error is ErrNoAccount, ErrDisabled, ErrNotOwner, or ErrConflict if the login
// already has another account.
func (s *Store) SignIn(ctx context.Context, address string, login Login, verifiedEmail string) (AccountID, error) {
	address = normalize(address)
	entry, err := s.backend.Directory.Find(ctx, address)
	if err != nil {
		return "", err
	}
	switch {
	case entry.Disabled:
		return "", ErrDisabled
	case login.Issuer == "" || login.Subject == "":
		return "", ErrNotOwner
	case entry.Login == login:
		return entry.ID, nil
	case entry.Login != (Login{}) || normalize(verifiedEmail) != address:
		return "", ErrNotOwner
	}
	return entry.ID, s.backend.Directory.Link(ctx, entry.ID, login)
}

// SignInLogin returns the account of a login. If it has none yet, it gets the one
// whose address is its verified email, as in SignIn. The errors are the same.
func (s *Store) SignInLogin(ctx context.Context, login Login, verifiedEmail string) (AccountID, error) {
	entry, err := s.backend.Directory.FindLogin(ctx, login)
	switch {
	case errors.Is(err, ErrNoAccount):
		return s.SignIn(ctx, verifiedEmail, login, verifiedEmail)
	case err != nil:
		return "", err
	case entry.Disabled:
		return "", ErrDisabled
	}
	return entry.ID, nil
}

// Open returns an account. Everyone in this process shares it, so that they hear
// about each other's changes.
func (s *Store) Open(ctx context.Context, id AccountID) (*Account, error) {
	s.mu.Lock()
	account, ok := s.accounts[id]
	s.mu.Unlock()
	if ok {
		return account, nil
	}
	// This can be slow, so don't make those who want another account wait.
	db, err := s.backend.Meta.Open(ctx, id)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if account, ok := s.accounts[id]; ok {
		return account, nil
	}
	account = &Account{
		id:       id,
		db:       db,
		blobs:    s.backend.Blobs,
		quota:    s.quota,
		now:      s.now,
		watchers: make(map[chan struct{}]struct{}),
	}
	s.accounts[id] = account
	return account, nil
}
