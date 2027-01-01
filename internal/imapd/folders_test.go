package imapd_test

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/m0wfo/plume/internal/store"
	"github.com/m0wfo/plume/internal/testservers"
)

func wantCode(t *testing.T, what string, err error, code imap.ResponseCode) {
	t.Helper()
	var imapErr *imap.Error
	if !errors.As(err, &imapErr) || imapErr.Type != imap.StatusResponseTypeNo || imapErr.Code != code {
		t.Errorf("%s: got %v, want NO with code %s", what, err, code)
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func appendTo(t *testing.T, c *imapclient.Client, folder, message string, options *imap.AppendOptions) (*imap.AppendData, error) {
	t.Helper()
	cmd := c.Append(folder, int64(len(message)), options)
	io.WriteString(cmd, message) // on error, the response says why
	cmd.Close()
	return cmd.Wait()
}

// add adds a message to a folder and returns its UID.
func add(t *testing.T, c *imapclient.Client, folder, subject string, flags ...imap.Flag) imap.UID {
	t.Helper()
	data, err := appendTo(t, c, folder, "Subject: "+subject+"\r\n\r\nHi\r\n", &imap.AppendOptions{Flags: flags})
	check(t, err)
	return data.UID
}

func selectFolder(t *testing.T, c *imapclient.Client, folder string) *imap.SelectData {
	t.Helper()
	data, err := c.Select(folder, nil).Wait()
	check(t, err)
	return data
}

// contents returns the UID, subject and flags of everything in a folder.
func contents(t *testing.T, c *imapclient.Client, folder string) string {
	t.Helper()
	if selectFolder(t, c, folder).NumMessages == 0 {
		return ""
	}
	var list []string
	for _, msg := range fetch(t, c, imap.SeqSet{{Start: 1}}, &imap.FetchOptions{UID: true, Envelope: true, Flags: true}) {
		line := fmt.Sprint(msg.UID, " ", msg.Envelope.Subject)
		for _, flag := range msg.Flags {
			line += " " + string(flag)
		}
		list = append(list, line)
	}
	return strings.Join(list, ", ")
}

func wantContents(t *testing.T, c *imapclient.Client, folder, want string) {
	t.Helper()
	if got := contents(t, c, folder); got != want {
		t.Errorf("%s has %q, want %q", folder, got, want)
	}
}

func list(t *testing.T, c *imapclient.Client, ref, pattern string, options *imap.ListOptions) string {
	t.Helper()
	folders, err := c.List(ref, pattern, options).Collect()
	check(t, err)
	var names []string
	for _, f := range folders {
		name := f.Mailbox
		if f.ChildInfo != nil && f.ChildInfo.Subscribed {
			name += "+"
		}
		names = append(names, name)
	}
	return strings.Join(names, " ")
}

func TestFolders(t *testing.T) { testservers.Each(t, testFolders) }

func testFolders(t *testing.T, backend store.Backend) {
	s := start(t, backend, 1<<20)
	c := s.open(t, alice, nil)
	if got := list(t, c, "", "*", nil); got != "Archive Drafts INBOX Junk Sent Trash" {
		t.Errorf("a new account has %s", got)
	}

	// Missing parents are created too.
	check(t, c.Create("Work/2026/Invoices", nil).Wait())
	check(t, c.Create("Work/Café & Bar/", nil).Wait())
	check(t, c.Create("inbox/Later", nil).Wait())
	want := "INBOX INBOX/Later Work Work/2026 Work/2026/Invoices Work/Café & Bar"
	names := func() string {
		var names []string
		for _, pattern := range []string{"INBOX*", "Work*", "Jobs*"} {
			names = append(names, strings.Fields(list(t, c, "", pattern, nil))...)
		}
		return strings.Join(names, " ")
	}
	if got := names(); got != want {
		t.Errorf("folders = %s", got)
	}
	for _, tt := range []struct {
		name string
		code imap.ResponseCode
	}{
		{"Work", imap.ResponseCodeAlreadyExists},
		{"INBOX", imap.ResponseCodeAlreadyExists},
		{"New//x", imap.ResponseCodeCannot},
		{"/New", imap.ResponseCodeCannot},
		{"New/a\tb", imap.ResponseCodeCannot},
		{"New" + strings.Repeat("/x", 20), imap.ResponseCodeCannot},
	} {
		wantCode(t, "CREATE "+tt.name, c.Create(tt.name, nil).Wait(), tt.code)
	}
	if got := list(t, c, "", "New*", nil); got != "" {
		t.Errorf("a refused CREATE left %s", got)
	}

	// Folders inside move along, and keep their messages and UIDVALIDITY.
	add(t, c, "Work/2026/Invoices", "a")
	before := selectFolder(t, c, "Work/2026/Invoices").UIDValidity
	check(t, c.Rename("Work", "Jobs/Old", nil).Wait())
	if got := names(); got != "INBOX INBOX/Later Jobs Jobs/Old Jobs/Old/2026 Jobs/Old/2026/Invoices Jobs/Old/Café & Bar" {
		t.Errorf("folders = %s", got)
	}
	if after := selectFolder(t, c, "Jobs/Old/2026/Invoices"); after.UIDValidity != before || after.NumMessages != 1 {
		t.Errorf("the renamed folder has %+v", after)
	}
	wantCode(t, "RENAME into itself", c.Rename("Jobs", "Jobs/New/x", nil).Wait(), imap.ResponseCodeCannot)
	wantCode(t, "RENAME to an existing name", c.Rename("Jobs/Old", "INBOX", nil).Wait(), imap.ResponseCodeAlreadyExists)
	wantCode(t, "RENAME nothing", c.Rename("Nope", "x/y", nil).Wait(), imap.ResponseCodeNonExistent)
	if got := list(t, c, "", "*/New*", nil) + list(t, c, "", "x*", nil); got != "" {
		t.Errorf("a refused RENAME left %s", got)
	}

	wantCode(t, "DELETE with folders inside", c.Delete("Jobs/Old/2026").Wait(), imap.ResponseCodeHasChildren)
	wantCode(t, "DELETE INBOX", c.Delete("Inbox").Wait(), imap.ResponseCodeCannot)
	check(t, c.Delete("Jobs/Old/2026/Invoices").Wait())
	wantCode(t, "DELETE again", c.Delete("Jobs/Old/2026/Invoices").Wait(), imap.ResponseCodeNonExistent)
	_, err := c.Select("Jobs/Old/2026/Invoices", nil).Wait()
	wantCode(t, "SELECT", err, imap.ResponseCodeNonExistent)
	check(t, c.Create("Jobs/Old/2026/Invoices", nil).Wait())
	if after := selectFolder(t, c, "Jobs/Old/2026/Invoices"); after.UIDValidity <= before || after.NumMessages != 0 {
		t.Errorf("the new folder has %+v, the old one had UIDVALIDITY %d", after, before)
	}

	if got := list(t, s.open(t, bob, nil), "", "*", nil); got != "Archive Drafts INBOX Junk Sent Trash" {
		t.Errorf("Bob has %s", got)
	}
}

func TestList(t *testing.T) { testservers.Each(t, testList) }

func testList(t *testing.T, backend store.Backend) {
	s := start(t, backend, 1<<20)
	c := s.open(t, alice, nil)
	for _, name := range []string{"Archive", "Drafts", "Junk", "Sent"} {
		check(t, c.Delete(name).Wait())
	}
	check(t, c.Create("a/b/c", nil).Wait())
	check(t, c.Create("a.b", nil).Wait())
	check(t, c.Subscribe("a/b/c").Wait())
	check(t, c.Unsubscribe("Trash").Wait())
	wantCode(t, "SUBSCRIBE", c.Subscribe("Nope").Wait(), imap.ResponseCodeNonExistent)

	subscribed := &imap.ListOptions{SelectSubscribed: true}
	recursive := &imap.ListOptions{SelectSubscribed: true, SelectRecursiveMatch: true}
	for _, tt := range []struct {
		ref, pattern string
		options      *imap.ListOptions
		want         string
	}{
		{"", "*", nil, "INBOX Trash a a.b a/b a/b/c"},
		{"", "%", nil, "INBOX Trash a a.b"},
		{"", "a.b", nil, "a.b"},
		{"", "a/%", nil, "a/b"},
		{"a/", "*", nil, "a/b a/b/c"},
		{"", "%/%/c", nil, "a/b/c"},
		{"", "inbox", nil, "INBOX"},
		{"", "INBO%", nil, "INBOX"},
		{"", "A", nil, ""},
		{"", strings.Repeat("*a", 100) + "b", nil, ""},
		{"", "*", subscribed, "INBOX a/b/c"},
		{"", "%", subscribed, "INBOX"},
		{"", "*", recursive, "INBOX a/b/c"},
		{"", "%", recursive, "INBOX a+"},
		{"", "*", &imap.ListOptions{SelectSpecialUse: true}, "Trash"},
	} {
		if got := list(t, c, tt.ref, tt.pattern, tt.options); got != tt.want {
			t.Errorf("LIST %+v %q %q: got %q, want %q", tt.options, tt.ref, tt.pattern, got, tt.want)
		}
	}

	add(t, c, "a", "1", imap.FlagSeen)
	add(t, c, "a", "2", imap.FlagDraft, imap.FlagDeleted)
	folders, err := c.List("", "a", &imap.ListOptions{ReturnSubscribed: true, ReturnStatus: &imap.StatusOptions{
		NumMessages: true, NumUnseen: true, NumDeleted: true, UIDNext: true, UIDValidity: true, Size: true,
	}}).Collect()
	check(t, err)
	if len(folders) != 1 || !slices.Equal(folders[0].Attrs, []imap.MailboxAttr{imap.MailboxAttrHasChildren}) {
		t.Fatalf("folders = %+v", folders)
	}
	if st := folders[0].Status; *st.NumMessages != 2 || *st.NumUnseen != 1 || *st.NumDeleted != 1 || st.UIDNext != 3 || st.UIDValidity == 0 || *st.Size != 36 {
		t.Errorf("status = %+v", st)
	}
}

func TestSpecialUse(t *testing.T) { testservers.Each(t, testSpecialUse) }

func testSpecialUse(t *testing.T, backend store.Backend) {
	s := start(t, backend, 1<<20)
	c := s.open(t, alice, nil)
	use := func(attrs ...imap.MailboxAttr) *imap.CreateOptions { return &imap.CreateOptions{SpecialUse: attrs} }
	wantCode(t, "a second Sent folder", c.Create("Sent Items", use(imap.MailboxAttrSent)).Wait(), "USEATTR")
	wantCode(t, "an unknown use", c.Create("Everything", use(imap.MailboxAttrAll)).Wait(), "USEATTR")
	check(t, c.Delete("Sent").Wait())
	check(t, c.Create("Sent Items", use(imap.MailboxAttrSent)).Wait())
	check(t, c.Rename("Sent Items", "Outgoing", nil).Wait())
	folders, err := c.List("", "Outgoing", nil).Collect()
	check(t, err)
	if len(folders) != 1 || !slices.Contains(folders[0].Attrs, imap.MailboxAttrSent) {
		t.Errorf("folders = %+v", folders)
	}
}

func TestRenameInbox(t *testing.T) { testservers.Each(t, testRenameInbox) }

func testRenameInbox(t *testing.T, backend store.Backend) {
	s := start(t, backend, 1<<20)
	c := s.open(t, alice, nil)
	check(t, c.Create("INBOX/Later", nil).Wait())
	add(t, c, "INBOX", "a", imap.FlagSeen)
	add(t, c, "INBOX", "b", imap.FlagDeleted)
	check(t, c.Rename("INBOX", "Old/2026", nil).Wait())
	wantContents(t, c, "Old/2026", `1 a \Seen, 2 b \Deleted`)
	wantContents(t, c, "INBOX", "")
	if got := list(t, c, "", "INBOX*", nil); got != "INBOX INBOX/Later" {
		t.Errorf("folders = %s", got)
	}
	s.send(t, hello, alice)
	wantContents(t, c, "INBOX", "3 Hello")
}

func TestAppend(t *testing.T) { testservers.Each(t, testAppend) }

func testAppend(t *testing.T, backend store.Backend) {
	s := start(t, backend, 6000)
	c := s.open(t, alice, nil)
	validity := selectFolder(t, c, "Sent").UIDValidity

	// It must come back exactly as it was sent, even with bare newlines.
	message := "Subject: Draft\nnot a header\n\nNot \x80 finished\r\n.\n"
	section := func(offset, size int64) string {
		body := &imap.FetchItemBodySection{Peek: true, Partial: &imap.SectionPartial{Offset: offset, Size: size}}
		msg := fetch(t, c, imap.UIDSetNum(1), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{body}})[0]
		return string(msg.BodySection[0].Bytes)
	}
	received := time.Date(2020, 2, 3, 4, 5, 6, 0, time.FixedZone("", -3600))
	data, err := appendTo(t, c, "Sent", message, &imap.AppendOptions{Time: received, Flags: []imap.Flag{imap.FlagSeen, "$Work"}})
	check(t, err)
	if data.UID != 1 || data.UIDValidity != validity {
		t.Errorf("APPENDUID %d %d, want %d 1", data.UIDValidity, data.UID, validity)
	}
	// The folder is open, so the client has been told.
	if n := c.Mailbox().NumMessages; n != 1 {
		t.Errorf("EXISTS %d, want 1", n)
	}
	body := &imap.FetchItemBodySection{Peek: true}
	msg := fetch(t, c, imap.UIDSetNum(1), &imap.FetchOptions{InternalDate: true, Flags: true, BodySection: []*imap.FetchItemBodySection{body}})[0]
	if got := string(msg.FindBodySection(body)); got != message {
		t.Errorf("message was changed: %q", got)
	}
	if !msg.InternalDate.Equal(received) || !slices.Equal(msg.Flags, []imap.Flag{imap.FlagSeen, "$work"}) {
		t.Errorf("date %v, flags %v", msg.InternalDate, msg.Flags)
	}

	if start, end, past := section(0, 7), section(9, 999), section(999, 9); start != "Subject" || end != message[9:] || past != "" {
		t.Errorf("parts of the message are %q, %q and %q", start, end, past)
	}

	_, err = appendTo(t, c, "Nope", message, nil)
	wantCode(t, "APPEND to no folder", err, imap.ResponseCodeTryCreate)
	_, err = appendTo(t, c, "Sent", strings.Repeat("x", 5001), nil)
	wantCode(t, "APPEND of a large message", err, imap.ResponseCodeTooBig)
	add(t, c, "Sent", strings.Repeat("x", 4000))
	_, err = appendTo(t, c, "Sent", strings.Repeat("x", 4000), nil)
	wantCode(t, "APPEND to a full account", err, imap.ResponseCodeOverQuota)
}

// If the connection breaks during APPEND, the part that arrived isn't a message.
func TestInterruptedAppend(t *testing.T) { testservers.Each(t, testInterruptedAppend) }

func testInterruptedAppend(t *testing.T, backend store.Backend) {
	s := start(t, backend, 1<<20)
	conn, err := net.Dial("tcp", s.imapAddr)
	check(t, err)
	fmt.Fprintf(conn, "a LOGIN %s secret\r\nb APPEND INBOX {500+}\r\nSubject: half", alice)
	check(t, conn.(*net.TCPConn).CloseWrite())
	_, err = io.ReadAll(conn) // until the server has given up
	check(t, err)
	if n := s.count(t, alice); n != 0 {
		t.Errorf("INBOX has %d messages, want 0", n)
	}
}

// lockedBuffer is a buffer for the client's log, which it writes from two
// goroutines: one for commands and one for responses.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestCopyAndMove(t *testing.T) { testservers.Each(t, testCopyAndMove) }

func testCopyAndMove(t *testing.T, backend store.Backend) {
	s := start(t, backend, 1<<20)
	var log lockedBuffer // the client sorts the UIDs, so look at the response itself
	c := s.open(t, alice, &imapclient.Options{DebugWriter: &log})
	for _, subject := range []string{"a", "b", "c", "d"} {
		add(t, c, "INBOX", subject)
	}

	// Archive gets b first. If it is copied again, it stays the same message.
	data, err := c.Copy(imap.UIDSetNum(2), "Archive").Wait()
	check(t, err)
	if data.SourceUIDs.String() != "2" || data.DestUIDs.String() != "1" || data.UIDValidity == 0 {
		t.Errorf("COPYUID %+v", data)
	}
	data, err = c.Copy(imap.UIDSetNum(1, 2, 3), "Archive").Wait()
	check(t, err)
	if want := fmt.Sprintf("[COPYUID %d 1:3 2,1,3]", data.UIDValidity); !strings.Contains(log.String(), want) {
		t.Errorf("no %s in %s", want, log.String())
	}
	// Flags are shared, but \Deleted isn't.
	check(t, c.Store(imap.UIDSetNum(2), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagSeen, imap.FlagDeleted}}, nil).Close())
	wantContents(t, c, "Archive", `1 b \Seen, 2 a, 3 c`)

	// Moving a message to where it is about to be expunged must save it.
	check(t, c.Store(imap.UIDSetNum(1), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close())
	selectFolder(t, c, "INBOX")
	moved, err := c.Move(imap.SeqSetNum(2, 4), "Archive").Wait()
	check(t, err)
	if moved.SourceUIDs.String() != "2,4" || moved.DestUIDs.String() != "1,4" {
		t.Errorf("COPYUID %s %s, want 2,4 1,4", moved.SourceUIDs, moved.DestUIDs)
	}
	if n := c.Mailbox().NumMessages; n != 2 {
		t.Errorf("INBOX has %d messages after MOVE, want 2", n)
	}
	wantContents(t, c, "INBOX", "1 a, 3 c")
	wantContents(t, c, "Archive", `1 b \Seen, 2 a, 3 c, 4 d`)

	// Refusals change nothing.
	_, err = c.Copy(imap.UIDSetNum(1), "Archive").Wait()
	wantCode(t, "COPY to the same folder", err, imap.ResponseCodeCannot)
	_, err = c.Move(imap.UIDSetNum(1), "Archive").Wait()
	wantCode(t, "MOVE to the same folder", err, imap.ResponseCodeCannot)
	_, err = c.Copy(imap.UIDSetNum(1), "Nope").Wait()
	wantCode(t, "COPY to no folder", err, imap.ResponseCodeTryCreate)
	if data, err := c.Copy(imap.UIDSetNum(99), "Trash").Wait(); err != nil || len(data.SourceUIDs) != 0 {
		t.Errorf("COPY of nothing: %+v, %v", data, err)
	}
	if _, err := c.Move(imap.UIDSetNum(99), "Trash").Wait(); err != nil {
		t.Errorf("MOVE of nothing: %v", err)
	}
	_, err = c.Select("Archive", &imap.SelectOptions{ReadOnly: true}).Wait()
	check(t, err)
	_, err = c.Move(imap.UIDSetNum(1), "Trash").Wait()
	wantCode(t, "MOVE from a read-only folder", err, "")
	wantContents(t, c, "Trash", "")

	// Deleting a folder keeps the messages that are in others too.
	check(t, c.Delete("Archive").Wait())
	wantContents(t, c, "INBOX", "1 a, 3 c")
}

// A client may not know yet that a message has been moved away, or even back.
func TestMovedElsewhere(t *testing.T) { testservers.Each(t, testMovedElsewhere) }

func testMovedElsewhere(t *testing.T, backend store.Backend) {
	s := start(t, backend, 1<<20)
	a := s.open(t, alice, nil)
	add(t, a, "INBOX", "x")
	b := s.open(t, alice, nil)

	move := func(c *imapclient.Client, from, to string) {
		t.Helper()
		selectFolder(t, c, from)
		_, err := c.Move(imap.SeqSetNum(1), to).Wait()
		check(t, err)
	}
	move(a, "INBOX", "Archive")
	if msgs := fetch(t, b, imap.SeqSetNum(1), &imap.FetchOptions{Envelope: true}); len(msgs) != 1 || msgs[0].Envelope.Subject != "x" {
		t.Errorf("the message changed before the client was told: %+v", msgs)
	}
	move(a, "Archive", "INBOX") // where it is now UID 2

	// These are about UID 1, which is gone.
	check(t, b.Store(imap.UIDSetNum(1), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close())
	data, err := b.Move(imap.UIDSetNum(1), "Trash").Wait()
	check(t, err)
	if data.SourceUIDs != nil && data.SourceUIDs.String() != "" {
		t.Errorf("MOVE of a message that is gone: %+v", data)
	}
	wantContents(t, a, "INBOX", "2 x")
	wantContents(t, a, "Trash", "")
}

func TestSelectedFolderDeleted(t *testing.T) { testservers.Each(t, testSelectedFolderDeleted) }

func testSelectedFolderDeleted(t *testing.T, backend store.Backend) {
	s := start(t, backend, 1<<20)
	a := s.open(t, alice, nil)
	check(t, a.Create("Work", nil).Wait())
	add(t, a, "Work", "x")
	add(t, a, "Work", "y")
	expunged := make(chan uint32, 2)
	b := s.open(t, alice, &imapclient.Options{UnilateralDataHandler: &imapclient.UnilateralDataHandler{
		Expunge: func(seqNum uint32) { expunged <- seqNum },
	}})
	selectFolder(t, b, "Work")
	check(t, a.Delete("Work").Wait())

	check(t, b.Noop().Wait())
	if len(expunged) != 2 {
		t.Errorf("the client was told about %d messages, want 2", len(expunged))
	}
	check(t, b.Expunge().Close())
	check(t, b.UnselectAndExpunge().Wait())
	wantContents(t, b, "INBOX", "")
}

func TestCapabilities(t *testing.T) { testservers.Each(t, testCapabilities) }

func testCapabilities(t *testing.T, backend store.Backend) {
	c := start(t, backend, 1<<20).open(t, alice, nil)
	caps, err := c.Capability().Wait()
	check(t, err)
	for _, want := range []imap.Cap{imap.CapMove, imap.CapUIDPlus, imap.CapSpecialUse, imap.CapListExtended, imap.CapAppendLimit} {
		if !caps.Has(want) {
			t.Errorf("%s is missing", want)
		}
	}
	ns, err := c.Namespace().Wait()
	check(t, err)
	if len(ns.Personal) != 1 || ns.Personal[0] != (imap.NamespaceDescriptor{Delim: '/'}) {
		t.Errorf("namespace = %+v", ns)
	}
	limit, err := c.Status("INBOX", &imap.StatusOptions{AppendLimit: true, DeletedStorage: true}).Wait()
	check(t, err)
	if got := *cmp.Or(limit.AppendLimit, new(uint32)); got != 5000 {
		t.Errorf("APPENDLIMIT %d", got)
	}
}
