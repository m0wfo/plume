// Package imapd serves the mailboxes of a store over IMAP. Each user has one
// folder, INBOX.
package imapd

import (
	"bufio"
	"bytes"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-message/textproto"

	"github.com/m0wfo/plume/internal/auth"
	"github.com/m0wfo/plume/internal/store"
)

const (
	inbox     = "INBOX"
	delimiter = '/'
)

var systemFlags = []imap.Flag{imap.FlagSeen, imap.FlagAnswered, imap.FlagFlagged, imap.FlagDeleted, imap.FlagDraft}

// closeTimeout is how long a client may take to read why it is disconnected.
const closeTimeout = 5 * time.Second

// Authenticator checks someone's password, as auth.Checker does. The password
// must be checked again at the returned time if the connection is still open.
type Authenticator interface {
	Check(address, password string, from netip.Addr) (again time.Time, err error)
}

// New creates an IMAP server for the mailboxes in st. A user's name is the
// address of their mailbox. Passwords are accepted without TLS.
func New(st *store.Store, authenticator Authenticator, log *slog.Logger) *imapserver.Server {
	// Everything is lost on restart, and message IDs start again at 1. A new
	// UIDVALIDITY tells clients to drop what they cached.
	uidValidity := uint32(time.Now().Unix())

	return imapserver.New(&imapserver.Options{
		NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &session{
				conn:          conn,
				store:         st,
				authenticator: authenticator,
				uidValidity:   uidValidity,
				closed:        make(chan struct{}),
			}, nil, nil
		},
		Caps: imap.CapSet{
			imap.CapIMAP4rev1: {},
			imap.CapUIDPlus:   {},
			imap.CapESearch:   {},
		},
		InsecureAuth: true,
		Logger:       slog.NewLogLogger(log.Handler(), slog.LevelError),
	})
}

// session is one IMAP connection.
type session struct {
	conn          *imapserver.Conn
	store         *store.Store
	authenticator Authenticator
	uidValidity   uint32
	closed        chan struct{}

	mbox *store.Mailbox // the user's mailbox, nil until they log in

	// pollMu keeps two Polls apart. Commands on a connection run one at a time,
	// but if it drops during IDLE, the library calls Poll while Idle still runs.
	pollMu sync.Mutex

	selected bool
	readOnly bool
	// view is what the client has been told is in the mailbox. A message's
	// sequence number is its index plus one, so view may only change along with
	// an EXISTS or EXPUNGE response. sync does that.
	view []store.Message
	// nextID is the lowest ID the client has not been told about.
	nextID uint32
}

var _ imapserver.Session = (*session)(nil)

func (s *session) Close() error {
	close(s.closed)
	return nil
}

func (s *session) Login(username, password string) error {
	var from netip.Addr
	if addr, ok := s.conn.NetConn().RemoteAddr().(*net.TCPAddr); ok {
		from = addr.AddrPort().Addr().Unmap()
	}
	again, err := s.authenticator.Check(username, password, from)
	if errors.Is(err, auth.ErrRefused) {
		return imapserver.ErrAuthFailed
	} else if err != nil {
		// Not AUTHENTICATIONFAILED, which makes mail apps ask for a new password.
		return errUnavailable
	}
	s.mbox = s.store.Mailbox(username)
	go s.keepChecking(username, password, from, again)
	return nil
}

// keepChecking disconnects the client once its password no longer works.
func (s *session) keepChecking(username, password string, from netip.Addr, again time.Time) {
	for {
		select {
		case <-time.After(time.Until(again)):
		case <-s.closed:
			return
		}
		var err error
		if again, err = s.authenticator.Check(username, password, from); err == nil {
			continue
		}
		// Bye waits for a response that is being written, and the client may have
		// stopped reading it.
		defer time.AfterFunc(closeTimeout, func() { s.conn.NetConn().Close() }).Stop()
		reason := "Sign in again"
		if !errors.Is(err, auth.ErrRefused) {
			reason = errUnavailable.Text
		}
		s.conn.Bye(reason)
		return
	}
}

func (s *session) Select(name string, options *imap.SelectOptions) (*imap.SelectData, error) {
	if err := checkInbox(name); err != nil {
		return nil, err
	}
	s.selected = true
	s.readOnly = options.ReadOnly
	s.view, s.nextID = s.mbox.Messages()

	data := &imap.SelectData{
		Flags:       systemFlags,
		NumMessages: uint32(len(s.view)),
		UIDNext:     imap.UID(s.nextID),
		UIDValidity: s.uidValidity,
	}
	if !s.readOnly {
		data.PermanentFlags = append(slices.Clone(systemFlags), imap.FlagWildcard)
	}
	unseen := slices.IndexFunc(s.view, func(msg store.Message) bool { return !hasFlag(msg, imap.FlagSeen) })
	data.FirstUnseenSeqNum = uint32(unseen + 1)
	return data, nil
}

func (s *session) Unselect() error {
	s.selected, s.view = false, nil
	return nil
}

func (s *session) List(w *imapserver.ListWriter, ref string, patterns []string, _ *imap.ListOptions) error {
	if len(patterns) == 0 { // the client is asking for the delimiter
		return w.WriteList(&imap.ListData{Attrs: []imap.MailboxAttr{imap.MailboxAttrNoSelect}, Delim: delimiter})
	}
	for _, pattern := range patterns {
		if imapserver.MatchList(inbox, delimiter, ref, pattern) {
			return w.WriteList(&imap.ListData{Mailbox: inbox, Delim: delimiter})
		}
	}
	return nil
}

func (s *session) Status(name string, options *imap.StatusOptions) (*imap.StatusData, error) {
	if err := checkInbox(name); err != nil {
		return nil, err
	}
	messages, nextID := s.mbox.Messages()
	var count, recent, unseen, deleted uint32
	var size int64
	for _, msg := range messages {
		count++
		size += int64(len(msg.Raw))
		if !hasFlag(msg, imap.FlagSeen) {
			unseen++
		}
		if hasFlag(msg, imap.FlagDeleted) {
			deleted++
		}
	}

	data := &imap.StatusData{Mailbox: inbox}
	if options.NumMessages {
		data.NumMessages = &count
	}
	if options.NumRecent {
		data.NumRecent = &recent
	}
	if options.NumUnseen {
		data.NumUnseen = &unseen
	}
	if options.NumDeleted {
		data.NumDeleted = &deleted
	}
	if options.Size {
		data.Size = &size
	}
	if options.UIDNext {
		data.UIDNext = imap.UID(nextID)
	}
	if options.UIDValidity {
		data.UIDValidity = s.uidValidity
	}
	return data, nil
}

// Poll tells the client what changed since it last heard from us.
func (s *session) Poll(w *imapserver.UpdateWriter, allowExpunge bool) error {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	if !s.selected {
		return nil
	}
	messages, nextID := s.mbox.Messages()
	current := make(map[uint32]store.Message, len(messages))
	for _, msg := range messages {
		current[msg.ID] = msg
	}

	if allowExpunge {
		// Go backwards, so that removing a message doesn't renumber the ones that
		// are still to be checked.
		for i := len(s.view) - 1; i >= 0; i-- {
			if _, ok := current[s.view[i].ID]; ok {
				continue
			}
			s.view = slices.Delete(s.view, i, i+1)
			if err := w.WriteExpunge(uint32(i + 1)); err != nil {
				return err
			}
		}
	}

	for i, old := range s.view {
		msg, ok := current[old.ID]
		if !ok || slices.Equal(msg.Flags, old.Flags) {
			continue
		}
		s.view[i] = msg
		if err := w.WriteMessageFlags(uint32(i+1), imap.UID(msg.ID), imapFlags(msg.Flags)); err != nil {
			return err
		}
	}

	known := len(s.view)
	for _, msg := range messages {
		if msg.ID >= s.nextID {
			s.view = append(s.view, msg)
		}
	}
	s.nextID = nextID
	if len(s.view) == known {
		return nil
	}
	return w.WriteNumMessages(uint32(len(s.view)))
}

func (s *session) Idle(w *imapserver.UpdateWriter, stop <-chan struct{}) error {
	if !s.selected {
		<-stop
		return nil
	}
	changes, unwatch := s.mbox.Watch()
	defer unwatch()
	for {
		if err := s.Poll(w, true); err != nil {
			return err
		}
		select {
		case <-changes:
		case <-stop:
			return nil
		}
	}
}

func (s *session) Fetch(w *imapserver.FetchWriter, numSet imap.NumSet, options *imap.FetchOptions) error {
	if len(options.BinarySection) > 0 || len(options.BinarySectionSize) > 0 {
		return errNotSupported
	}
	markSeen := !s.readOnly && slices.ContainsFunc(options.BodySection, func(section *imap.FetchItemBodySection) bool {
		return !section.Peek
	})

	for _, i := range s.resolve(numSet) {
		writeFlags := options.Flags
		if markSeen && !hasFlag(s.view[i], imap.FlagSeen) {
			s.updateFlags(i, imap.StoreFlagsAdd, []string{storeFlag(imap.FlagSeen)})
			writeFlags = true
		}
		if err := writeMessage(w.CreateMessage(uint32(i+1)), s.view[i], options, writeFlags); err != nil {
			return err
		}
	}
	return nil
}

func writeMessage(w *imapserver.FetchResponseWriter, msg store.Message, options *imap.FetchOptions, writeFlags bool) error {
	w.WriteUID(imap.UID(msg.ID))
	if writeFlags {
		w.WriteFlags(imapFlags(msg.Flags))
	}
	if options.InternalDate {
		w.WriteInternalDate(msg.Received)
	}
	if options.RFC822Size {
		w.WriteRFC822Size(int64(len(msg.Raw)))
	}
	if options.Envelope {
		// On a malformed header, this still returns the fields before the error.
		header, _ := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(msg.Raw)))
		w.WriteEnvelope(imapserver.ExtractEnvelope(header))
	}
	if options.BodyStructure != nil {
		w.WriteBodyStructure(imapserver.ExtractBodyStructure(bytes.NewReader(msg.Raw)))
	}
	for _, section := range options.BodySection {
		body := imapserver.ExtractBodySection(bytes.NewReader(msg.Raw), section)
		bw := w.WriteBodySection(section, int64(len(body)))
		_, writeErr := bw.Write(body)
		if err := bw.Close(); writeErr == nil {
			writeErr = err
		}
		if writeErr != nil {
			w.Close()
			return writeErr
		}
	}
	return w.Close()
}

func (s *session) Store(w *imapserver.FetchWriter, numSet imap.NumSet, change *imap.StoreFlags, _ *imap.StoreOptions) error {
	if s.readOnly {
		return errReadOnly
	}
	flags := make([]string, len(change.Flags))
	for i, flag := range change.Flags {
		flags[i] = storeFlag(flag)
	}
	for _, i := range s.resolve(numSet) {
		s.updateFlags(i, change.Op, flags)
		if change.Silent {
			continue
		}
		if err := writeMessage(w.CreateMessage(uint32(i+1)), s.view[i], &imap.FetchOptions{}, true); err != nil {
			return err
		}
	}
	return nil
}

// updateFlags changes the flags of the message at an index in the view, here
// and in the store.
func (s *session) updateFlags(i int, op imap.StoreFlagsOp, change []string) {
	flags, ok := s.mbox.UpdateFlags(s.view[i].ID, func(old []string) []string {
		switch op {
		case imap.StoreFlagsAdd:
			return slices.Concat(old, change)
		case imap.StoreFlagsDel:
			return slices.DeleteFunc(slices.Clone(old), func(flag string) bool { return slices.Contains(change, flag) })
		default:
			return change
		}
	})
	if ok { // otherwise the message is gone, and the next Poll will say so
		s.view[i].Flags = flags
	}
}

func (s *session) Expunge(_ *imapserver.ExpungeWriter, uids *imap.UIDSet) error {
	if s.readOnly {
		return errReadOnly
	}
	// "*" is resolved against the view, so look up the IDs first.
	var ids map[uint32]bool
	if uids != nil {
		ids = make(map[uint32]bool)
		for _, i := range s.resolve(*uids) {
			ids[s.view[i].ID] = true
		}
	}
	s.mbox.DeleteFunc(func(msg store.Message) bool {
		return hasFlag(msg, imap.FlagDeleted) && (uids == nil || ids[msg.ID])
	})
	return nil // the library calls Poll next, which tells the client
}

// resolve returns the indexes in the view of the messages in a number set.
func (s *session) resolve(numSet imap.NumSet) []int {
	var indexes []int
	match := s.matcher(numSet)
	for i := range s.view {
		if match(i) {
			indexes = append(indexes, i)
		}
	}
	return indexes
}

// matcher returns a function that reports whether the message at an index in
// the view is in the number set. In a set, 0 stands for "*", the last message.
func (s *session) matcher(numSet imap.NumSet) func(i int) bool {
	var last uint32
	contains := func(start, stop, num uint32) bool {
		if start == 0 {
			start = last
		}
		if stop == 0 {
			stop = last
		}
		return min(start, stop) <= num && num <= max(start, stop)
	}

	switch set := numSet.(type) {
	case imap.SeqSet:
		last = uint32(len(s.view))
		return func(i int) bool {
			return slices.ContainsFunc(set, func(r imap.SeqRange) bool {
				return contains(r.Start, r.Stop, uint32(i+1))
			})
		}
	case imap.UIDSet:
		if len(s.view) > 0 {
			last = s.view[len(s.view)-1].ID
		}
		return func(i int) bool {
			return slices.ContainsFunc(set, func(r imap.UIDRange) bool {
				return contains(uint32(r.Start), uint32(r.Stop), s.view[i].ID)
			})
		}
	default:
		return func(int) bool { return false }
	}
}

// The commands below need folders other than INBOX, or a way to add messages,
// and there is neither yet.

func (s *session) Create(string, *imap.CreateOptions) error { return errNotSupported }

func (s *session) Delete(string) error { return errNotSupported }

func (s *session) Rename(string, string, *imap.RenameOptions) error { return errNotSupported }

func (s *session) Copy(imap.NumSet, string) (*imap.CopyData, error) { return nil, errNotSupported }

func (s *session) Append(string, imap.LiteralReader, *imap.AppendOptions) (*imap.AppendData, error) {
	return nil, errNotSupported
}

// Subscribe succeeds for INBOX, which always counts as subscribed.
func (s *session) Subscribe(name string) error { return checkInbox(name) }

func (s *session) Unsubscribe(string) error { return errNotSupported }

var (
	errNotSupported = &imap.Error{
		Type: imap.StatusResponseTypeNo,
		Code: imap.ResponseCodeCannot,
		Text: "Not supported by this server",
	}
	errUnavailable = &imap.Error{
		Type: imap.StatusResponseTypeNo,
		Code: imap.ResponseCodeUnavailable,
		Text: "Can't check your password right now, try again later",
	}
	errReadOnly = &imap.Error{
		Type: imap.StatusResponseTypeNo,
		Text: "Mailbox is open read-only",
	}
)

func checkInbox(name string) error {
	if strings.EqualFold(name, inbox) {
		return nil
	}
	return &imap.Error{
		Type: imap.StatusResponseTypeNo,
		Code: imap.ResponseCodeNonExistent,
		Text: "No such mailbox",
	}
}

// storeFlag returns the form in which the store keeps a flag. IMAP flags ignore
// case.
func storeFlag(flag imap.Flag) string {
	return strings.ToLower(string(flag))
}

func hasFlag(msg store.Message, flag imap.Flag) bool {
	return msg.HasFlag(storeFlag(flag))
}

// imapFlags undoes storeFlag. It restores the usual capitals of system flags,
// because not every client ignores case.
func imapFlags(flags []string) []imap.Flag {
	out := make([]imap.Flag, len(flags))
	for i, flag := range flags {
		out[i] = imap.Flag(flag)
		for _, system := range systemFlags {
			if storeFlag(system) == flag {
				out[i] = system
			}
		}
	}
	return out
}
