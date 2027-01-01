package outbound_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-smtp"

	"github.com/m0wfo/plume/internal/outbound"
	"github.com/m0wfo/plume/internal/store"
	"github.com/m0wfo/plume/internal/store/memory"
	"github.com/m0wfo/plume/internal/testservers"
)

const (
	alice = "alice@example.com"
	raw   = "From: alice@example.com\nTo: b@x.org\n\nHi\n"
)

type send func(raw string, to ...string) error

// start returns an account, and a function that sends from it through a relay.
func start(t *testing.T, backend store.Backend, relay *testservers.Relay, change func(*outbound.Config)) (*store.Account, send) {
	t.Helper()
	st := store.New(backend, 1<<20)
	id, err := st.AddAccount(t.Context(), alice, store.Login{})
	if err != nil {
		t.Fatal(err)
	}
	account, err := st.Open(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	config := outbound.Config{Addr: relay.Addr, Username: testservers.RelayUsername, Password: testservers.RelayPassword, TLS: relay.TLS()}
	if change != nil {
		change(&config)
	}
	sender, err := outbound.New(config, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sender.Close)
	return account, func(raw string, to ...string) error {
		return sender.Send(t.Context(), account, alice, crlf(raw), to)
	}
}

func crlf(s string) []byte { return []byte(strings.ReplaceAll(s, "\n", "\r\n")) }

func wantReason(t *testing.T, what string, err error, want outbound.Reason) {
	t.Helper()
	var failure *outbound.Error
	if !errors.As(err, &failure) || failure.Reason != want || failure.Detail == "" {
		t.Errorf("%s: %v, want reason %d", what, err, want)
	}
}

// TestMessage checks that a message arrives as it was written, apart from what
// nobody else should see.
func TestMessage(t *testing.T) {
	t.Parallel()
	relay := testservers.NewRelay(t, true)
	_, send := start(t, memory.New(), relay, nil)
	const signed = "Content-Type: multipart/signed;\n\tboundary=a\nSubject: =?utf-8?q?Caf=C3=A9?=\nMessage-ID: <1@example.com>\n\n" +
		"preamble \n--a\n\n.dot\n..\n Héllo  \n\n--a\nContent-Type: application/pgp-signature\n\nx\n--a--\n"
	err := send("Return-Path: <x@x.org>\nFrom: Alice <ALICE@example.com>\nTo: b@x.org\nbcc: hidden@x.org,\n other@x.org\nSender: boss@example.com\n"+
		"X-SES-CONFIGURATION-SET: x\nX-Mozilla-Status: 1\n"+signed, "b@x.org", "hidden@x.org", "B@x.org")
	if err != nil {
		t.Fatal(err)
	}
	sent, _ := relay.Sent()
	want := testservers.RelayedMail{From: alice, To: []string{"b@x.org", "hidden@x.org"}, Data: string(crlf("From: Alice <ALICE@example.com>\nTo: b@x.org\n" + signed))}
	if len(sent) != 1 || !reflect.DeepEqual(sent[0], want) {
		t.Errorf("sent %+q\nwant %+q", sent, want)
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	relay := testservers.NewRelay(t, true)
	_, send := start(t, memory.New(), relay, nil)
	many := make([]string, outbound.MaxRecipients+1)
	for i := range many {
		many[i] = fmt.Sprint(i, "@x.org")
	}
	const from = "From: alice@example.com\n"
	one := []string{"b@x.org"}
	for name, tt := range map[string]struct {
		raw    string
		to     []string
		reason outbound.Reason
	}{
		"someone else":      {"From: bob@example.com\n\nHi", one, outbound.ForbiddenFrom},
		"also someone else": {"From: alice@example.com, bob@example.com\n\nHi", one, outbound.ForbiddenFrom},
		"two From fields":   {from + from + "\nHi", one, outbound.ForbiddenFrom},
		"nobody":            {"Subject: Hi\n\nHi", one, outbound.ForbiddenFrom},
		"no recipients":     {from + "\nHi", nil, outbound.NoRecipients},
		"too many":          {from + "\nHi", many, outbound.TooManyRecipients},
		"no address":        {from + "\nHi", []string{"b@x.org", "b@x.org>\r\nRCPT TO:<c@x.org"}, outbound.InvalidRecipients},
		"not ASCII":         {from + "\nHi", []string{"zoë@x.org"}, outbound.InvalidRecipients},
		"refused recipient": {from + "\nHi", []string{"b@x.org", "unknown@example.org"}, outbound.InvalidRecipients},
		"too large":         {from + "\n" + strings.Repeat("x", outbound.MaxMessageBytes), one, outbound.TooLarge},
	} {
		wantReason(t, name, send(tt.raw, tt.to...), tt.reason)
	}
	if sent, attempts := relay.Sent(); len(sent) != 0 || attempts != 0 {
		t.Errorf("the relay got %d messages in %d attempts", len(sent), attempts)
	}
}

// TestAnswers checks what plume does with the answers that SES documents.
func TestAnswers(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		code     int
		message  string
		attempts int // until plume gives up
		reason   outbound.Reason
	}{
		{554, "Message rejected: Email address is not verified.", 1, outbound.Rejected},
		{552, "Message is too long.", 1, outbound.TooLarge},
		{454, "Throttling failure: Maximum sending rate exceeded", 4, outbound.Unavailable},
		{451, "Temporary service failure", 4, outbound.Unavailable},
	} {
		t.Run(tt.message, func(t *testing.T) {
			t.Parallel()
			relay := testservers.NewRelay(t, true)
			_, send := start(t, memory.New(), relay, nil)
			relay.Refuse(&smtp.SMTPError{Code: tt.code, EnhancedCode: smtp.NoEnhancedCode, Message: tt.message})
			err := send(raw, "b@x.org")
			wantReason(t, tt.message, err, tt.reason)
			if tt.reason != outbound.TooLarge && !strings.Contains(err.Error(), tt.message) {
				t.Errorf("the user is told only %v", err)
			}
			if _, attempts := relay.Sent(); attempts != tt.attempts {
				t.Errorf("%d attempts, want %d", attempts, tt.attempts)
			}
		})
	}
}

// TestLostAnswer checks that plume doesn't send a message again by itself if it may
// have been sent, because SES would send it twice.
func TestLostAnswer(t *testing.T) {
	t.Parallel()
	relay := testservers.NewRelay(t, true)
	_, send := start(t, memory.New(), relay, nil)
	relay.LoseAnswers(1)
	wantReason(t, "lost answer", send(raw, "b@x.org"), outbound.Uncertain)
	if sent, attempts := relay.Sent(); len(sent) != 1 || attempts != 1 {
		t.Errorf("sent %d messages in %d attempts", len(sent), attempts)
	}
}

// TestSecrets checks that the password goes only to the right server, and encrypted.
func TestSecrets(t *testing.T) {
	t.Parallel()
	relay, plain := testservers.NewRelay(t, true), testservers.NewRelay(t, false)
	for name, tt := range map[string]struct {
		relay  *testservers.Relay
		change func(*outbound.Config)
		reason outbound.Reason
	}{
		"no STARTTLS":         {plain, nil, outbound.Unavailable},
		"unknown certificate": {relay, func(c *outbound.Config) { c.TLS = nil }, outbound.Unavailable},
		"other server": {relay, func(c *outbound.Config) {
			c.Addr, c.Dial = "smtp.example.com:587", dialer(relay)
		}, outbound.Unavailable},
		"wrong password": {relay, func(c *outbound.Config) { c.Password = "wrong" }, outbound.Rejected},
	} {
		_, send := start(t, memory.New(), tt.relay, tt.change)
		wantReason(t, name, send(raw, "b@x.org"), tt.reason)
		if sent, _ := tt.relay.Sent(); len(sent) != 0 {
			t.Errorf("%s: the message was sent", name)
		}
	}
	for _, addr := range []string{"localhost", "localhost:465", ":587"} {
		if _, err := outbound.New(outbound.Config{Addr: addr, Username: "a", Password: "b"}, slog.Default()); err == nil {
			t.Errorf("%s was accepted", addr)
		}
	}
}

// dialer connects to the relay, whatever the address.
func dialer(relay *testservers.Relay) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, relay.Addr)
	}
}

// TestReply checks that a reply joins the conversation, although it refers to a
// message ID that SES made up.
func TestReply(t *testing.T) { testservers.Each(t, testReply) }

func testReply(t *testing.T, backend store.Backend) {
	relay := testservers.NewRelay(t, true)
	account, send := start(t, backend, relay, func(c *outbound.Config) {
		c.Addr, c.Dial = testservers.RelayHost+":587", dialer(relay)
	})
	mailboxes, _, err := account.Mailboxes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	message := func(id string) string {
		return "From: alice@example.com\nTo: b@x.org\nSubject: Lunch\nMessage-ID: <" + id + "@example.com>\n\nHi"
	}
	save := func(id string) store.Email {
		t.Helper()
		email, err := account.Add(t.Context(), store.NewEmail{Mailboxes: []store.MailboxID{mailboxes[0].ID}, Message: crlf(message(id))})
		if err != nil {
			t.Fatal(err)
		}
		return email
	}
	reply := func(to int, attempt int) store.Email {
		t.Helper()
		email, err := account.Deliver(t.Context(), store.Delivery{Message: crlf(fmt.Sprintf(
			"Message-ID: <%d.%d@x.org>\nIn-Reply-To: <0102-%d-000000@eu-west-1.amazonses.com>\nSubject: Re: Lunch\n\nYes", to, attempt, to))})
		if err != nil {
			t.Fatal(err)
		}
		return email
	}

	// Webmail saves a draft first.
	draft := save("draft")
	if err := send(message("draft"), "b@x.org"); err != nil {
		t.Fatal(err)
	}
	if reply(0, 0).Thread != draft.Thread {
		t.Error("the reply is in another thread")
	}
	after, _, err := account.Emails(t.Context(), []store.EmailID{draft.ID})
	if err != nil || after[0].Changed != draft.Changed {
		t.Errorf("the sent email changed: %+v, %v", after, err)
	}

	// A mail app saves its copy afterwards.
	if err := send(message("app"), "b@x.org"); err != nil {
		t.Fatal(err)
	}
	copied := save("app")
	for i := 0; ; i++ {
		email := reply(1, i)
		if email.Thread == copied.Thread {
			return
		}
		// The next try must not join this one.
		if _, err := account.Destroy(t.Context(), []store.EmailID{email.ID}); err != nil {
			t.Fatal(err)
		}
		if i == 100 {
			t.Fatal("the reply is in another thread")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestSentMessageID(t *testing.T) {
	for _, tt := range []struct{ host, answer, want string }{
		{"email-smtp.eu-south-1.amazonaws.com", "Ok 0102-a-000000", "0102-a-000000@eu-south-1.amazonses.com"},
		{"email-smtp.us-east-1.amazonaws.com", "Ok 0100-a-000000", "0100-a-000000@email.amazonses.com"},
		{"email-smtp.eu-west-1.api.aws", "Ok 0102-a-000000", "0102-a-000000@eu-west-1.amazonses.com"},
		{"email-smtp-fips.us-west-2.amazonaws.com", "Ok 0101-a-000000", "0101-a-000000@us-west-2.amazonses.com"},
		{"email-smtp.eu-south-1.amazonaws.com", "queued as <x>", ""},
		{"smtp.example.com", "Ok 0102-a-000000", ""},
	} {
		if got := outbound.SentMessageID(tt.host, tt.answer); got != tt.want {
			t.Errorf("%s, %s: %q, want %q", tt.host, tt.answer, got, tt.want)
		}
	}
}
