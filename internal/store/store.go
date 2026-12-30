// Package store keeps mail in memory. It knows nothing about SMTP, IMAP or
// JMAP, so that any of them can sit in front of it.
package store

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	ErrNoMailbox   = errors.New("no such mailbox")
	ErrMailboxFull = errors.New("mailbox full")
)

// Message is a stored message. Messages are handed out by value and share Raw
// and Flags with the store, so callers must not modify either slice.
type Message struct {
	// ID is unique within a mailbox. Later messages always have higher IDs, and
	// IDs are never reused.
	ID       uint32
	Received time.Time
	Raw      []byte
	Flags    []string // sorted
}

// HasFlag reports whether the message has the flag.
func (m Message) HasFlag(flag string) bool {
	_, ok := slices.BinarySearch(m.Flags, flag)
	return ok
}

// Store holds a fixed set of mailboxes, one for each address.
type Store struct {
	mu        sync.Mutex // guards the contents of every mailbox
	mailboxes map[string]*Mailbox
	quota     int64
}

// New creates a store with an empty mailbox for each address. Each mailbox
// holds at most quota bytes of messages.
func New(addresses []string, quota int64) *Store {
	s := &Store{mailboxes: make(map[string]*Mailbox), quota: quota}
	for _, address := range addresses {
		s.mailboxes[strings.ToLower(address)] = &Mailbox{
			mu:       &s.mu,
			nextID:   1,
			watchers: make(map[chan struct{}]struct{}),
		}
	}
	return s
}

// Mailbox returns the mailbox for an address, ignoring case, or nil if there is
// none.
func (s *Store) Mailbox(address string) *Mailbox {
	return s.mailboxes[strings.ToLower(address)]
}

// Deliver adds a message to the mailbox of every address, or to none of them if
// it returns an error. The store keeps raw, so the caller must not modify it
// afterwards.
func (s *Store) Deliver(addresses []string, raw []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var targets []*Mailbox
	for _, address := range addresses {
		mbox := s.Mailbox(address)
		if mbox == nil {
			return ErrNoMailbox
		}
		if mbox.size+int64(len(raw)) > s.quota {
			return ErrMailboxFull
		}
		if !slices.Contains(targets, mbox) {
			targets = append(targets, mbox)
		}
	}

	now := time.Now()
	for _, mbox := range targets {
		mbox.messages = append(mbox.messages, Message{ID: mbox.nextID, Received: now, Raw: raw})
		mbox.nextID++
		mbox.size += int64(len(raw))
		mbox.notify()
	}
	return nil
}

// Mailbox is a list of messages, oldest first.
type Mailbox struct {
	mu       *sync.Mutex
	messages []Message
	nextID   uint32
	size     int64
	watchers map[chan struct{}]struct{}
}

// Messages returns the current messages in ID order, and the ID that the next
// message will get.
func (m *Mailbox) Messages() (messages []Message, nextID uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.messages), m.nextID
}

// UpdateFlags replaces the flags of a message with the result of update, which
// must not modify its argument. It returns the new flags, or false if the
// message no longer exists.
func (m *Mailbox) UpdateFlags(id uint32, update func(flags []string) []string) ([]string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	i, ok := slices.BinarySearchFunc(m.messages, id, func(msg Message, id uint32) int {
		return int(int64(msg.ID) - int64(id))
	})
	if !ok {
		return nil, false
	}
	flags := slices.Clone(update(m.messages[i].Flags))
	slices.Sort(flags)
	flags = slices.Compact(flags)
	if !slices.Equal(flags, m.messages[i].Flags) {
		m.messages[i].Flags = flags
		m.notify()
	}
	return flags, true
}

// DeleteFunc removes the messages for which del returns true.
func (m *Mailbox) DeleteFunc(del func(Message) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	before := len(m.messages)
	m.messages = slices.DeleteFunc(m.messages, func(msg Message) bool {
		if !del(msg) {
			return false
		}
		m.size -= int64(len(msg.Raw))
		return true
	})
	if len(m.messages) != before {
		m.notify()
	}
}

// Watch returns a channel that receives a value after the mailbox changes.
// Changes that happen before the value is read are merged into one. Call stop
// when done.
func (m *Mailbox) Watch() (changes <-chan struct{}, stop func()) {
	ch := make(chan struct{}, 1)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.watchers[ch] = struct{}{}
	return ch, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.watchers, ch)
	}
}

// notify wakes the watchers. m.mu must be held.
func (m *Mailbox) notify() {
	for ch := range m.watchers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
