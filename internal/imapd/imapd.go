// Package imapd serves the accounts of a store over IMAP. For now, it shows only
// the INBOX of each account.
package imapd

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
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
	Check(ctx context.Context, address, password string, from netip.Addr) (id store.AccountID, again time.Time, err error)
}

// New creates an IMAP server for the accounts in st. A user's name is the address
// of their account. Passwords are accepted without TLS.
func New(st *store.Store, authenticator Authenticator, log *slog.Logger) *imapserver.Server {
	return imapserver.New(&imapserver.Options{
		NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			ctx, cancel := context.WithCancel(context.Background())
			return &session{
				ctx:           ctx,
				cancel:        cancel,
				conn:          conn,
				store:         st,
				authenticator: authenticator,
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
	ctx           context.Context // done when the connection closes
	cancel        context.CancelFunc
	conn          *imapserver.Conn
	store         *store.Store
	authenticator Authenticator

	// The user's account and the mailbox that INBOX is, once they have logged in.
	account *store.Account
	inbox   store.MailboxID

	// pollMu keeps two Polls apart. Commands on a connection run one at a time,
	// but if it drops during IDLE, the library calls Poll while Idle still runs.
	pollMu sync.Mutex

	selected bool
	readOnly bool
	// view is what the client has been told is in the mailbox. A message's
	// sequence number is its index plus one, so view may only change along with
	// an EXISTS or EXPUNGE response. sync does that.
	view []store.IndexEntry
	// nextUID is the lowest UID the client has not been told about.
	nextUID store.UID
	// told is the last state that the client knows everything about.
	told store.State
}

var _ imapserver.Session = (*session)(nil)

func (s *session) Close() error {
	s.cancel()
	return nil
}

func (s *session) Login(username, password string) error {
	var from netip.Addr
	if addr, ok := s.conn.NetConn().RemoteAddr().(*net.TCPAddr); ok {
		from = addr.AddrPort().Addr().Unmap()
	}
	id, again, err := s.authenticator.Check(s.ctx, username, password, from)
	if errors.Is(err, auth.ErrRefused) {
		return imapserver.ErrAuthFailed
	} else if err != nil {
		// Not AUTHENTICATIONFAILED, which makes mail apps ask for a new password.
		return errUnavailable
	}
	account, err := s.store.Open(s.ctx, id)
	if err != nil {
		return err
	}
	mailboxes, _, err := account.Mailboxes(s.ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(mailboxes, func(m store.Mailbox) bool { return m.Role == store.Inbox })
	if i < 0 {
		return store.ErrNoMailbox
	}
	s.account, s.inbox = account, mailboxes[i].ID
	go s.keepChecking(username, password, from, again)
	return nil
}

// keepChecking disconnects the client once its password no longer works.
func (s *session) keepChecking(username, password string, from netip.Addr, again time.Time) {
	for {
		select {
		case <-time.After(time.Until(again)):
		case <-s.ctx.Done():
			return
		}
		var err error
		if _, again, err = s.authenticator.Check(s.ctx, username, password, from); err == nil {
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
	mailbox, view, state, err := s.load()
	if err != nil {
		return nil, err
	}
	s.selected = true
	s.readOnly = options.ReadOnly
	s.view, s.nextUID, s.told = view, mailbox.UIDNext, state

	data := &imap.SelectData{
		Flags:       systemFlags,
		NumMessages: uint32(len(s.view)),
		UIDNext:     imap.UID(s.nextUID),
		UIDValidity: mailbox.UIDValidity,
	}
	if !s.readOnly {
		data.PermanentFlags = append(slices.Clone(systemFlags), imap.FlagWildcard)
	}
	unseen := slices.IndexFunc(s.view, func(msg store.IndexEntry) bool { return !hasFlag(msg, imap.FlagSeen) })
	data.FirstUnseenSeqNum = uint32(unseen + 1)
	return data, nil
}

// load returns the INBOX and what is in it.
func (s *session) load() (store.Mailbox, []store.IndexEntry, store.State, error) {
	mailboxes, _, err := s.account.Mailboxes(s.ctx)
	if err != nil {
		return store.Mailbox{}, nil, store.State{}, err
	}
	i := slices.IndexFunc(mailboxes, func(m store.Mailbox) bool { return m.ID == s.inbox })
	if i < 0 {
		return store.Mailbox{}, nil, store.State{}, store.ErrNoMailbox
	}
	mailbox := mailboxes[i]
	index, state, err := s.account.Index(s.ctx, s.inbox)
	// More mail may have arrived between the two calls.
	mailbox.UIDNext = max(mailbox.UIDNext, afterLast(index))
	return mailbox, index, state, err
}

// afterLast returns the UID after the last one in an index.
func afterLast(index []store.IndexEntry) store.UID {
	if len(index) == 0 {
		return 1
	}
	return index[len(index)-1].UID + 1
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
	mailbox, index, _, err := s.load()
	if err != nil {
		return nil, err
	}
	var count, recent, unseen, deleted uint32
	var size int64
	for _, msg := range index {
		count++
		size += msg.Size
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
		data.UIDNext = imap.UID(mailbox.UIDNext)
	}
	if options.UIDValidity {
		data.UIDValidity = mailbox.UIDValidity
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
	if state, err := s.account.State(s.ctx); err != nil {
		return err
	} else if state == s.told {
		return nil
	}
	index, state, err := s.account.Index(s.ctx, s.inbox)
	if err != nil {
		return err
	}
	current := make(map[store.UID]store.IndexEntry, len(index))
	for _, msg := range index {
		current[msg.UID] = msg
	}

	if allowExpunge {
		// Go backwards, so that removing a message doesn't renumber the ones that
		// are still to be checked.
		for i := len(s.view) - 1; i >= 0; i-- {
			if _, ok := current[s.view[i].UID]; ok {
				continue
			}
			s.view = slices.Delete(s.view, i, i+1)
			if err := w.WriteExpunge(uint32(i + 1)); err != nil {
				return err
			}
		}
	}

	for i, old := range s.view {
		msg, ok := current[old.UID]
		if !ok || slices.Equal(msg.Keywords, old.Keywords) && msg.Deleted == old.Deleted {
			continue
		}
		s.view[i] = msg
		if err := w.WriteMessageFlags(uint32(i+1), imap.UID(msg.UID), imapFlags(msg)); err != nil {
			return err
		}
	}

	known := len(s.view)
	for _, msg := range index {
		if msg.UID >= s.nextUID {
			s.view = append(s.view, msg)
		}
	}
	s.nextUID = max(s.nextUID, afterLast(index))
	if len(s.view) != known {
		if err := w.WriteNumMessages(uint32(len(s.view))); err != nil {
			return err
		}
	}
	if allowExpunge { // otherwise look again next time
		s.told = state
	}
	return nil
}

func (s *session) Idle(w *imapserver.UpdateWriter, stop <-chan struct{}) error {
	if !s.selected {
		<-stop
		return nil
	}
	changes, unwatch := s.account.Watch()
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

	indexes := s.resolve(numSet)
	newlySeen := make(map[int]bool)
	if markSeen {
		var unseen []int
		for _, i := range indexes {
			if !hasFlag(s.view[i], imap.FlagSeen) {
				unseen = append(unseen, i)
				newlySeen[i] = true
			}
		}
		if err := s.updateFlags(unseen, imap.StoreFlagsAdd, []imap.Flag{imap.FlagSeen}); err != nil {
			return err
		}
	}

	envelopes := make(map[store.EmailID]*imap.Envelope)
	if options.Envelope {
		ids := make([]store.EmailID, len(indexes))
		for j, i := range indexes {
			ids[j] = s.view[i].ID
		}
		emails, _, err := s.account.Emails(s.ctx, ids)
		if err != nil {
			return err
		}
		for _, email := range emails {
			if !email.Envelope.TooLarge {
				envelopes[email.ID] = imapEnvelope(email.Envelope)
			}
		}
	}

	for _, i := range indexes {
		msg := s.view[i]
		envelope := envelopes[msg.ID]
		var raw []byte
		if options.BodyStructure != nil || len(options.BodySection) > 0 || options.Envelope && envelope == nil {
			var err error
			if raw, err = s.raw(msg.ID); errors.Is(err, store.ErrNoEmail) {
				continue // destroyed long ago, and the client hasn't asked for news since
			} else if err != nil {
				return err
			}
		}
		if options.Envelope && envelope == nil { // too large, or destroyed without the client knowing
			// On a malformed header, this still returns the fields before the error.
			header, _ := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(raw)))
			envelope = imapserver.ExtractEnvelope(header)
		}
		if err := writeMessage(w.CreateMessage(uint32(i+1)), msg, envelope, raw, options, options.Flags || newlySeen[i]); err != nil {
			return err
		}
	}
	return nil
}

// raw returns the whole message.
func (s *session) raw(id store.EmailID) ([]byte, error) {
	r, err := s.account.Raw(s.ctx, id)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

// writeMessage writes what the options ask for. The envelope and the raw message
// are needed only for some of them.
func writeMessage(w *imapserver.FetchResponseWriter, msg store.IndexEntry, envelope *imap.Envelope, raw []byte, options *imap.FetchOptions, writeFlags bool) error {
	w.WriteUID(imap.UID(msg.UID))
	if writeFlags {
		w.WriteFlags(imapFlags(msg))
	}
	if options.InternalDate {
		w.WriteInternalDate(msg.ReceivedAt)
	}
	if options.RFC822Size {
		w.WriteRFC822Size(msg.Size)
	}
	if options.Envelope {
		w.WriteEnvelope(envelope)
	}
	if options.BodyStructure != nil {
		w.WriteBodyStructure(imapserver.ExtractBodyStructure(bytes.NewReader(raw)))
	}
	for _, section := range options.BodySection {
		body := imapserver.ExtractBodySection(bytes.NewReader(raw), section)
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
	indexes := s.resolve(numSet)
	if err := s.updateFlags(indexes, change.Op, change.Flags); err != nil || change.Silent {
		return err
	}
	for _, i := range indexes {
		if err := writeMessage(w.CreateMessage(uint32(i+1)), s.view[i], nil, nil, &imap.FetchOptions{}, true); err != nil {
			return err
		}
	}
	return nil
}

// updateFlags changes the flags of the messages at some indexes in the view, here
// and in the store.
func (s *session) updateFlags(indexes []int, op imap.StoreFlagsOp, flags []imap.Flag) error {
	keywords, deleted := storeFlags(flags)
	updates := make([]store.EmailUpdate, len(indexes))
	for j, i := range indexes {
		u := store.EmailUpdate{ID: s.view[i].ID}
		switch op {
		case imap.StoreFlagsAdd:
			u.AddKeywords = keywords
		case imap.StoreFlagsDel:
			u.RemoveKeywords = keywords
		default:
			u.SetKeywords = &keywords
		}
		if deleted || op == imap.StoreFlagsSet {
			u.SetDeleted = map[store.MailboxID]bool{s.inbox: deleted && op != imap.StoreFlagsDel}
		}
		updates[j] = u
	}

	results, err := s.account.Update(s.ctx, updates)
	for j, result := range results {
		if result.Err != nil {
			if !errors.Is(result.Err, store.ErrNoEmail) {
				err = cmp.Or(err, result.Err)
			}
			continue // if the message is gone, the next Poll says so
		}
		msg := &s.view[indexes[j]]
		msg.Keywords = result.Email.Keywords
		for _, p := range result.Email.Placements {
			if p.Mailbox == s.inbox && p.UID == msg.UID {
				msg.Deleted = p.Deleted
			}
		}
	}
	return err
}

func (s *session) Expunge(_ *imapserver.ExpungeWriter, uids *imap.UIDSet) error {
	if s.readOnly {
		return errReadOnly
	}
	// "*" is resolved against the view, so look up the UIDs there.
	given := make(map[store.UID]bool)
	if uids != nil {
		for _, i := range s.resolve(*uids) {
			given[s.view[i].UID] = true
		}
	}
	index, _, err := s.account.Index(s.ctx, s.inbox)
	if err != nil {
		return err
	}
	var ids []store.EmailID
	for _, msg := range index {
		if msg.Deleted && (uids == nil || given[msg.UID]) {
			ids = append(ids, msg.ID)
		}
	}
	// The library calls Poll next, which tells the client.
	return s.account.Expunge(s.ctx, s.inbox, ids)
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
			last = uint32(s.view[len(s.view)-1].UID)
		}
		return func(i int) bool {
			return slices.ContainsFunc(set, func(r imap.UIDRange) bool {
				return contains(uint32(r.Start), uint32(r.Stop), uint32(s.view[i].UID))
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

// systemKeywords are the keywords that IMAP has its own names for.
var systemKeywords = map[store.Keyword]imap.Flag{
	store.Seen:     imap.FlagSeen,
	store.Answered: imap.FlagAnswered,
	store.Flagged:  imap.FlagFlagged,
	store.Draft:    imap.FlagDraft,
}

// storeFlags returns the keywords that stand for some flags, and whether \Deleted
// is one of the flags. IMAP flags ignore case. Clients can't change other flags
// that begin with a backslash, so it leaves those out.
func storeFlags(flags []imap.Flag) (keywords []store.Keyword, deleted bool) {
	for _, flag := range flags {
		if strings.EqualFold(string(flag), string(imap.FlagDeleted)) {
			deleted = true
			continue
		}
		keyword := store.Keyword(strings.ToLower(string(flag)))
		for k, system := range systemKeywords {
			if strings.EqualFold(string(flag), string(system)) {
				keyword = k
			}
		}
		if !strings.HasPrefix(string(keyword), `\`) {
			keywords = append(keywords, keyword)
		}
	}
	return keywords, deleted
}

func hasFlag(msg store.IndexEntry, flag imap.Flag) bool {
	keywords, deleted := storeFlags([]imap.Flag{flag})
	return deleted && msg.Deleted || len(keywords) > 0 && slices.Contains(msg.Keywords, keywords[0])
}

func imapFlags(msg store.IndexEntry) []imap.Flag {
	flags := make([]imap.Flag, 0, len(msg.Keywords)+1)
	for _, keyword := range msg.Keywords {
		flags = append(flags, cmp.Or(systemKeywords[keyword], imap.Flag(keyword)))
	}
	if msg.Deleted {
		flags = append(flags, imap.FlagDeleted)
	}
	return flags
}

func imapEnvelope(e store.Envelope) *imap.Envelope {
	return &imap.Envelope{
		Date:      e.SentAt,
		Subject:   e.Subject,
		From:      imapAddresses(e.From),
		Sender:    imapAddresses(e.Sender),
		ReplyTo:   imapAddresses(e.ReplyTo),
		To:        imapAddresses(e.To),
		Cc:        imapAddresses(e.CC),
		Bcc:       imapAddresses(e.BCC),
		InReplyTo: e.InReplyTo,
		MessageID: strings.Join(e.MessageID[:min(1, len(e.MessageID))], ""),
	}
}

func imapAddresses(addresses []store.Address) []imap.Address {
	var out []imap.Address
	for _, address := range addresses {
		if at := strings.LastIndexByte(address.Email, '@'); at >= 0 {
			out = append(out, imap.Address{Name: address.Name, Mailbox: address.Email[:at], Host: address.Email[at+1:]})
		}
	}
	return out
}
