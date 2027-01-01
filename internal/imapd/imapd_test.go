package imapd_test

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/textproto"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"github.com/m0wfo/plume/internal/auth"
	"github.com/m0wfo/plume/internal/imapd"
	"github.com/m0wfo/plume/internal/smtpd"
	"github.com/m0wfo/plume/internal/store"
	"github.com/m0wfo/plume/internal/testservers"
)

const (
	alice = "alice@example.com"
	bob   = "bob@example.com"
	hello = "From: Carol <carol@example.org>\r\nTo: alice@example.com\r\nSubject: Hello\r\n" +
		"Date: Tue, 29 Dec 2026 10:00:00 +0000\r\n\r\nLunch tomorrow?\r\n.\r\nCarol\r\n"
)

type servers struct{ smtpAddr, imapAddr string }

// authFunc checks passwords in tests.
type authFunc func(password string) (time.Time, error)

type authenticator struct {
	*store.Store
	check authFunc
}

func (a authenticator) Check(ctx context.Context, address, password string, _ netip.Addr) (store.AccountID, time.Time, error) {
	again, err := a.check(password)
	if err != nil {
		return "", again, err
	}
	id, err := a.ByAddress(ctx, address)
	return id, again, err
}

// start runs both servers with accounts for Alice and Bob, whose password is
// "secret".
func start(t *testing.T, backend store.Backend, quota int64) servers {
	t.Helper()
	return startWith(t, backend, quota, func(password string) (time.Time, error) {
		if password != "secret" {
			return time.Time{}, auth.ErrRefused
		}
		return time.Now().Add(time.Hour), nil
	})
}

func startWith(t *testing.T, backend store.Backend, quota int64, check authFunc) servers {
	t.Helper()
	log := slog.New(slog.DiscardHandler)
	st := store.New(backend, quota)
	for _, address := range []string{alice, bob} {
		if _, err := st.AddAccount(t.Context(), address, store.Login{}); err != nil {
			t.Fatal(err)
		}
	}
	smtpServer := smtpd.New(st, "mx.example.com", 1000, log)
	smtpTLS, err := smtpd.TLSConfig("", "", "mx.example.com", log)
	if err != nil {
		t.Fatal(err)
	}
	smtpServer.TLSConfig = smtpTLS
	imapServer := imapd.New(st, authenticator{st, check}, 5000, log)

	listen := func() net.Listener {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	smtpListener, imapListener := listen(), listen()
	go smtpServer.Serve(smtpListener)
	go imapServer.Serve(imapListener)
	t.Cleanup(func() {
		smtpServer.Close()
		imapServer.Close()
	})
	return servers{smtpListener.Addr().String(), imapListener.Addr().String()}
}

func (s servers) send(t *testing.T, msg string, to ...string) {
	t.Helper()
	if err := s.trySend(msg, to...); err != nil {
		t.Fatal(err)
	}
}

func (s servers) trySend(msg string, to ...string) error {
	c, err := smtp.Dial(s.smtpAddr)
	if err != nil {
		return err
	}
	defer c.Close()
	return c.SendMail("carol@example.org", to, strings.NewReader(msg))
}

// open logs in and selects INBOX.
func (s servers) open(t *testing.T, user string, options *imapclient.Options) *imapclient.Client {
	t.Helper()
	c, err := imapclient.DialInsecure(s.imapAddr, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.Login(user, "secret").Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	return c
}

// count returns the number of messages in a user's INBOX.
func (s servers) count(t *testing.T, user string) uint32 {
	t.Helper()
	data, err := s.open(t, user, nil).Status("INBOX", &imap.StatusOptions{NumMessages: true}).Wait()
	if err != nil {
		t.Fatal(err)
	}
	return *data.NumMessages
}

func fetch(t *testing.T, c *imapclient.Client, set imap.NumSet, options *imap.FetchOptions) []*imapclient.FetchMessageBuffer {
	t.Helper()
	msgs, err := c.Fetch(set, options).Collect()
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}

func wantSMTPCode(t *testing.T, err error, code int) {
	t.Helper()
	var smtpErr *smtp.SMTPError
	if !errors.As(err, &smtpErr) || smtpErr.Code != code {
		t.Errorf("got error %v, want SMTP code %d", err, code)
	}
}

func TestReceiveAndRead(t *testing.T) { testservers.Each(t, testReceiveAndRead) }

func testReceiveAndRead(t *testing.T, backend store.Backend) {
	s := start(t, backend, 1<<20)
	s.send(t, hello, "Alice@Example.com")

	c := s.open(t, alice, nil)
	body := &imap.FetchItemBodySection{}
	msgs := fetch(t, c, imap.SeqSetNum(1), &imap.FetchOptions{Envelope: true, BodySection: []*imap.FetchItemBodySection{body}})
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if got := msgs[0].Envelope.Subject; got != "Hello" {
		t.Errorf("subject = %q", got)
	}
	raw := string(msgs[0].FindBodySection(body))
	if !strings.HasSuffix(raw, "\r\n"+hello) {
		t.Errorf("message was changed: %q", raw)
	}
	if !strings.HasPrefix(raw, "Return-Path: <carol@example.org>\r\nReceived: from ") {
		t.Errorf("trace headers are missing: %q", raw)
	}
	if !slices.Contains(msgs[0].Flags, imap.FlagSeen) {
		t.Errorf("reading the body did not set \\Seen: %v", msgs[0].Flags)
	}

	if n := s.count(t, bob); n != 0 {
		t.Errorf("Bob has %d messages, want 0", n)
	}
}

func TestStartTLS(t *testing.T) { testservers.Each(t, testStartTLS) }

func testStartTLS(t *testing.T, backend store.Backend) {
	s := start(t, backend, 1<<20)
	s.send(t, hello, alice) // in the clear, which still has to work

	conn, err := net.Dial("tcp", s.smtpAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(time.Minute))
	// expect reads one reply, and returns all its lines.
	expect := func(r *textproto.Conn, code int) string {
		t.Helper()
		_, text, err := r.ReadResponse(code)
		if err != nil {
			t.Fatal(err)
		}
		return text
	}
	plain := textproto.NewConn(conn)
	expect(plain, 220)
	plain.PrintfLine("EHLO mail.example.org")
	if caps := expect(plain, 250); !strings.Contains(caps, "STARTTLS") {
		t.Fatalf("STARTTLS is not offered: %s", caps)
	}
	plain.PrintfLine("MAIL FROM:<mallory@example.org>")
	expect(plain, 250)
	// Someone on the network could add a command after STARTTLS, so that it seems to
	// have come over TLS.
	io.WriteString(conn, "STARTTLS\r\nRCPT TO:<"+bob+">\r\n")
	expect(plain, 220)

	encrypted := tls.Client(conn, &tls.Config{InsecureSkipVerify: true}) // as most mail servers do
	if err := encrypted.Handshake(); err != nil {
		t.Fatal(err)
	}
	if err := encrypted.ConnectionState().PeerCertificates[0].VerifyHostname("mx.example.com"); err != nil {
		t.Error(err)
	}
	c := textproto.NewConn(encrypted)
	c.PrintfLine("RCPT TO:<%s>", alice)
	if _, _, err := c.ReadResponse(502); err != nil {
		t.Errorf("the sender from before TLS was kept, or the added command was obeyed: %v", err)
	}
	c.PrintfLine("EHLO mail.example.org")
	if caps := expect(c, 250); strings.Contains(caps, "STARTTLS") {
		t.Errorf("STARTTLS is offered again: %s", caps)
	}
	c.PrintfLine("MAIL FROM:<carol@example.org>")
	expect(c, 250)
	c.PrintfLine("RCPT TO:<%s>", alice)
	expect(c, 250)
	c.PrintfLine("DATA")
	expect(c, 354)
	w := c.DotWriter()
	io.WriteString(w, hello)
	w.Close()
	expect(c, 250)

	body := &imap.FetchItemBodySection{}
	msgs := fetch(t, s.open(t, alice, nil), imap.SeqSet{{Start: 1}}, &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{body}})
	if len(msgs) != 2 {
		t.Fatalf("got %d messages, want 2", len(msgs))
	}
	for i, protocol := range []string{"ESMTP", "ESMTPS"} {
		if raw := string(msgs[i].FindBodySection(body)); !strings.Contains(raw, "by mx.example.com with "+protocol+"; ") {
			t.Errorf("the Received header doesn't say %s: %q", protocol, raw)
		}
	}
	if n := s.count(t, bob); n != 0 {
		t.Errorf("Bob has %d messages, want 0", n)
	}
}

func TestSMTPRefusals(t *testing.T) { testservers.Each(t, testSMTPRefusals) }

func testSMTPRefusals(t *testing.T, backend store.Backend) {
	s := start(t, backend, 1000)
	wantSMTPCode(t, s.trySend(hello, "someone@elsewhere.example"), 550)
	wantSMTPCode(t, s.trySend(hello+strings.Repeat("x\r\n", 1000), alice), 552)

	var err error
	for range 10 {
		if err = s.trySend(hello, alice); err != nil {
			break
		}
	}
	wantSMTPCode(t, err, 452)

	// Bob has room. The sender must try again because of Alice, but Bob must not
	// get the message twice.
	msg := "Message-ID: <1@example.org>\r\n" + hello
	for range 2 {
		wantSMTPCode(t, s.trySend(msg, bob, alice), 452)
	}
	if n := s.count(t, bob); n != 1 {
		t.Errorf("Bob has %d messages, want 1", n)
	}
}

func TestLoginFailure(t *testing.T) { testservers.Each(t, testLoginFailure) }

func testLoginFailure(t *testing.T, backend store.Backend) {
	s := startWith(t, backend, 1<<20, func(password string) (time.Time, error) {
		if password == "wrong" {
			return time.Time{}, auth.ErrRefused
		}
		return time.Time{}, auth.ErrUnavailable
	})
	c, err := imapclient.DialInsecure(s.imapAddr, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// Only the first code may make a mail app ask for a new password.
	for password, code := range map[string]imap.ResponseCode{
		"wrong":   imap.ResponseCodeAuthenticationFailed,
		"unknown": imap.ResponseCodeUnavailable,
	} {
		for how, err := range map[string]error{
			"LOGIN":        c.Login(alice, password).Wait(),
			"AUTHENTICATE": c.Authenticate(sasl.NewPlainClient("", alice, password)),
		} {
			var imapErr *imap.Error
			if !errors.As(err, &imapErr) || imapErr.Code != code {
				t.Errorf("%s with %s: got %v, want code %s", how, password, err, code)
			}
		}
	}
}

// A connection that stays open, even in IDLE, must end when its password stops
// working.
func TestDisconnectedWhenPasswordStopsWorking(t *testing.T) {
	testservers.Each(t, testDisconnectedWhenPasswordStopsWorking)
}

func testDisconnectedWhenPasswordStopsWorking(t *testing.T, backend store.Backend) {
	for _, reason := range []error{auth.ErrRefused, auth.ErrUnavailable} {
		var checks atomic.Int32
		s := startWith(t, backend, 1<<20, func(string) (time.Time, error) {
			if checks.Add(1) == 4 {
				return time.Time{}, reason
			}
			return time.Now().Add(100 * time.Millisecond), nil
		})
		c := s.open(t, alice, nil)
		if _, err := c.Idle(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-c.Closed():
		case <-time.After(5 * time.Second):
			t.Errorf("still connected after %v", reason)
		}
		if n := checks.Load(); n != 4 {
			t.Errorf("checked %d times, want 4", n)
		}
	}
}

// While one client deletes a message, another must keep its sequence numbers
// until the server has told it about the deletion.
func TestExpungeSeenByAnotherClient(t *testing.T) {
	testservers.Each(t, testExpungeSeenByAnotherClient)
}

func testExpungeSeenByAnotherClient(t *testing.T, backend store.Backend) {
	s := start(t, backend, 1<<20)
	for range 3 {
		s.send(t, hello, alice)
	}
	a := s.open(t, alice, nil)
	expunged := make(chan uint32, 3)
	b := s.open(t, alice, &imapclient.Options{UnilateralDataHandler: &imapclient.UnilateralDataHandler{
		Expunge: func(seqNum uint32) { expunged <- seqNum },
	}})

	store := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}}
	if err := a.Store(imap.SeqSetNum(1, 2), store, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if seqs, err := a.UIDExpunge(imap.UIDSetNum(1)).Collect(); err != nil || !slices.Equal(seqs, []uint32{1}) {
		t.Fatalf("UID EXPUNGE 1 = %v, %v", seqs, err)
	}

	if msgs := fetch(t, b, imap.SeqSetNum(3), nil); len(msgs) != 1 || msgs[0].UID != 3 {
		t.Errorf("message 3 changed before the client was told: %v", msgs)
	}
	if err := b.Noop().Wait(); err != nil {
		t.Fatal(err)
	}
	select {
	case seqNum := <-expunged:
		if seqNum != 1 {
			t.Errorf("EXPUNGE %d, want 1", seqNum)
		}
	default:
		t.Error("NOOP did not report the deletion")
	}
	if msgs := fetch(t, b, imap.SeqSetNum(2), nil); len(msgs) != 1 || msgs[0].UID != 3 {
		t.Errorf("message 2 should now be UID 3: %v", msgs)
	}
}

func TestIdleReportsNewMail(t *testing.T) { testservers.Each(t, testIdleReportsNewMail) }

func testIdleReportsNewMail(t *testing.T, backend store.Backend) {
	s := start(t, backend, 1<<20)
	exists := make(chan uint32, 1)
	c := s.open(t, alice, &imapclient.Options{UnilateralDataHandler: &imapclient.UnilateralDataHandler{
		Mailbox: func(data *imapclient.UnilateralDataMailbox) {
			if data.NumMessages != nil {
				exists <- *data.NumMessages
			}
		},
	}})
	idle, err := c.Idle()
	if err != nil {
		t.Fatal(err)
	}
	s.send(t, hello, alice)
	select {
	case n := <-exists:
		if n != 1 {
			t.Errorf("EXISTS %d, want 1", n)
		}
	case <-time.After(5 * time.Second):
		t.Error("IDLE did not report the new message")
	}
	if err := idle.Close(); err != nil {
		t.Fatal(err)
	}
	if err := idle.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestExamineIsReadOnly(t *testing.T) { testservers.Each(t, testExamineIsReadOnly) }

func testExamineIsReadOnly(t *testing.T, backend store.Backend) {
	s := start(t, backend, 1<<20)
	s.send(t, hello, alice)
	c := s.open(t, alice, nil)
	if _, err := c.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		t.Fatal(err)
	}
	fetch(t, c, imap.SeqSetNum(1), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{{}}})
	if msgs := fetch(t, c, imap.SeqSetNum(1), &imap.FetchOptions{Flags: true}); len(msgs[0].Flags) != 0 {
		t.Errorf("reading set flags: %v", msgs[0].Flags)
	}
	store := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}}
	if err := c.Store(imap.SeqSetNum(1), store, nil).Close(); err == nil {
		t.Error("STORE succeeded")
	}
	if err := c.Expunge().Close(); err == nil {
		t.Error("EXPUNGE succeeded")
	}
}

func TestSearch(t *testing.T) { testservers.Each(t, testSearch) }

func testSearch(t *testing.T, backend store.Backend) {
	s := start(t, backend, 1<<20)
	s.send(t, hello, alice)
	s.send(t, "Subject: =?utf-8?q?Caf=C3=A9?=\r\nContent-Type: text/plain; charset=utf-8\r\n"+
		"Content-Transfer-Encoding: quoted-printable\r\n\r\nCr=C3=A8me br=C3=BBl=C3=A9e\r\n", alice)
	c := s.open(t, alice, nil)
	if err := c.Store(imap.UIDSetNum(1), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagSeen}}, nil).Close(); err != nil {
		t.Fatal(err)
	}

	header := func(key, value string) *imap.SearchCriteria {
		return &imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: key, Value: value}}}
	}
	day := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	for name, tt := range map[string]struct {
		criteria *imap.SearchCriteria
		want     []imap.UID
	}{
		"all":             {&imap.SearchCriteria{}, []imap.UID{1, 2}},
		"seen":            {&imap.SearchCriteria{Flag: []imap.Flag{imap.FlagSeen}}, []imap.UID{1}},
		"unseen":          {&imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagSeen}}, []imap.UID{2}},
		"from":            {header("From", "CAROL"), []imap.UID{1}},
		"encoded subject": {header("Subject", "café"), []imap.UID{2}},
		"encoded body":    {&imap.SearchCriteria{Body: []string{"brûlée"}}, []imap.UID{2}},
		"body not header": {&imap.SearchCriteria{Body: []string{"Hello"}}, nil},
		"text in header":  {&imap.SearchCriteria{Text: []string{"hello"}}, []imap.UID{1}},
		"not":             {&imap.SearchCriteria{Not: []imap.SearchCriteria{*header("From", "carol")}}, []imap.UID{2}},
		"sent on":         {&imap.SearchCriteria{SentSince: day, SentBefore: day.AddDate(0, 0, 1)}, []imap.UID{1}},
		"last":            {&imap.SearchCriteria{SeqNum: []imap.SeqSet{{{Start: 0, Stop: 0}}}}, []imap.UID{2}},
		"past the end":    {&imap.SearchCriteria{UID: []imap.UIDSet{{{Start: 9, Stop: 0}}}}, []imap.UID{2}},
	} {
		data, err := c.UIDSearch(tt.criteria, nil).Wait()
		if err != nil {
			t.Errorf("%s: %v", name, err)
		} else if got := data.AllUIDs(); !slices.Equal(got, tt.want) {
			t.Errorf("%s: got %v, want %v", name, got, tt.want)
		}
	}
}

func TestFlags(t *testing.T) { testservers.Each(t, testFlags) }

func testFlags(t *testing.T, backend store.Backend) {
	s := start(t, backend, 1<<20)
	s.send(t, hello, alice)
	c := s.open(t, alice, nil)
	for _, tt := range []struct {
		op          imap.StoreFlagsOp
		flags, want []imap.Flag
	}{
		{imap.StoreFlagsAdd, []imap.Flag{`\sEEN`, "$Work", `\Deleted`}, []imap.Flag{"$work", `\Deleted`, `\Seen`}},
		{imap.StoreFlagsDel, []imap.Flag{`\Deleted`, "$WORK"}, []imap.Flag{`\Seen`}},
		{imap.StoreFlagsAdd, []imap.Flag{`\Deleted`}, []imap.Flag{`\Deleted`, `\Seen`}},
		{imap.StoreFlagsSet, []imap.Flag{`\Flagged`, `\Answered`, `\Draft`}, []imap.Flag{`\Answered`, `\Draft`, `\Flagged`}},
		{imap.StoreFlagsSet, nil, nil},
	} {
		for _, get := range []func() ([]*imapclient.FetchMessageBuffer, error){
			c.Store(imap.SeqSetNum(1), &imap.StoreFlags{Op: tt.op, Flags: tt.flags}, nil).Collect,
			c.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{Flags: true}).Collect,
		} {
			msgs, err := get()
			if err != nil || len(msgs) != 1 {
				t.Fatalf("got %d messages, %v", len(msgs), err)
			}
			got := msgs[0].Flags
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("after %v %v: got %v, want %v", tt.op, tt.flags, got, tt.want)
			}
		}
	}
}

// A client may ask for a message that another one has just deleted.
func TestFetchAfterExpungeElsewhere(t *testing.T) {
	testservers.Each(t, testFetchAfterExpungeElsewhere)
}

func testFetchAfterExpungeElsewhere(t *testing.T, backend store.Backend) {
	s := start(t, backend, 1<<20)
	s.send(t, hello, alice)
	a, b := s.open(t, alice, nil), s.open(t, alice, nil)
	options := &imap.FetchOptions{
		Envelope: true, InternalDate: true, RFC822Size: true, BodyStructure: &imap.FetchItemBodyStructure{},
		BodySection: []*imap.FetchItemBodySection{{Peek: true}},
	}
	before := fetch(t, b, imap.SeqSetNum(1), options)

	if err := a.Store(imap.SeqSetNum(1), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.Expunge().Close(); err != nil {
		t.Fatal(err)
	}
	if after := fetch(t, b, imap.SeqSetNum(1), options); !reflect.DeepEqual(after, before) {
		t.Errorf("got %+v, want %+v", after[0], before[0])
	}
	if env := before[0].Envelope; env.Subject != "Hello" || env.From[0].Addr() != "carol@example.org" || env.From[0].Name != "Carol" {
		t.Errorf("envelope = %+v", env)
	}
}
