package outbound_test

import (
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/m0wfo/plume/internal/outbound"
	"github.com/m0wfo/plume/internal/store"
	"github.com/m0wfo/plume/internal/store/memory"
	"github.com/m0wfo/plume/internal/testservers"
)

const alice = "alice@example.com"

func start(t *testing.T, backend store.Backend) (*testservers.Resend, *store.Account, func(raw string, to ...string) error) {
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
	service := testservers.NewResend(t)
	sender := outbound.New(service.Client(), slog.New(slog.DiscardHandler))
	t.Cleanup(sender.Close)
	return service, account, func(raw string, to ...string) error {
		return sender.Send(t.Context(), account, alice, outbound.Message{Raw: crlf(raw), Recipients: to, ID: "1"})
	}
}

func crlf(s string) []byte { return []byte(strings.ReplaceAll(s, "\n", "\r\n")) }

// TestContent checks that recipients get what the message says, although Resend
// puts it together again.
func TestContent(t *testing.T) {
	t.Parallel()
	const from = "From: Alice <alice@example.com>\nTo: b@x.org\n"
	for name, tt := range map[string]struct {
		raw  string
		to   []string
		want string // fields of SentMail that matter
	}{
		"plain": {
			from + "Subject: =?utf-8?q?Caf=C3=A9?=\nDate: Fri, 1 Jan 2027 10:00:00 +0000\nMessage-ID: <1@x>\nIn-Reply-To: <0@x>\n" +
				"References: <00@x>\n <0@x>\nX-Mozilla-Status: 1\n\nHi\nthere\n",
			[]string{"b@x.org"},
			`Alice <alice@example.com> [b@x.org] [] [] "" "Café" "Hi\nthere\n" "" map[In-Reply-To:<0@x> References:<00@x> <0@x>]`,
		},
		"recipients": {
			"From: \"A, lice\" <ALICE@example.com>\nReply-To: r@x.org\nTo: =?utf-8?q?Zo=C3=AB?= <z@x.org>, z@X.org, \"B. C\" <b@x.org>\nCc: z@x.org, c@x.org\nBcc: d@x.org\n\nHi",
			[]string{"d@x.org", "c@x.org", "B@x.org", "z@x.org", "e@x.org", "E@x.org"},
			`"A, lice" <ALICE@example.com> [Zoë <z@x.org> "B. C" <b@x.org>] [c@x.org] [d@x.org e@x.org] "r@x.org" "" "Hi" "" map[]`,
		},
		"only hidden recipients": {
			"From: alice@example.com\nTo: undisclosed-recipients:;\nBcc: b@x.org\n\nHi",
			[]string{"b@x.org", "c@x.org"},
			`alice@example.com [alice@example.com] [] [b@x.org c@x.org] "" "" "Hi" "" map[]`,
		},
		"everything": {
			from + "Content-Type: multipart/mixed; boundary=a\n\n" +
				"--a\nContent-Type: multipart/alternative; boundary=b\n\n" +
				"--b\nContent-Type: text/plain; charset=iso-8859-1\nContent-Transfer-Encoding: quoted-printable\n\nH=E9llo\n" +
				"--b\nContent-Type: multipart/related; boundary=c\n\n" +
				"--c\nContent-Type: text/html; charset=utf-8\n\n<p>Héllo<img src=\"cid:logo\">\n" +
				"--c\nContent-Type: image/png\nContent-ID: <logo>\nContent-Disposition: inline\nContent-Transfer-Encoding: base64\n\nAAEC\n--c--\n" +
				"--b--\n" +
				"--a\nContent-Type: application/pdf; name=\"a b.pdf\"\nContent-Disposition: attachment\nContent-ID: <pdf>\nContent-Transfer-Encoding: base64\n\nJVBERg==\n" +
				"--a\nContent-Type: text/calendar; method=REQUEST; charset=utf-8\n\nBEGIN\n" +
				"--a--\n",
			[]string{"b@x.org"},
			`Alice <alice@example.com> [b@x.org] [] [] "" "" "Héllo" "<p>Héllo<img src=\"cid:logo\">" map[]` +
				` attachment-1.png image/png logo "\x00\x01\x02" a b.pdf application/pdf  "%PDF" attachment-3.ics text/calendar; charset=utf-8; method=REQUEST  "BEGIN"`,
		},
		"text around an attachment": {
			from + "Content-Type: multipart/mixed; boundary=a\n\n--a\n\nbefore <\n--a\nContent-Type: image/gif; name=a.gif\n\nGIF\n--a\nContent-Type: text/html\n\n<b>after</b>\n--a--\n",
			[]string{"b@x.org"},
			`Alice <alice@example.com> [b@x.org] [] [] "" "" "" "<div style=\"white-space: pre-wrap\">before &lt;</div><b>after</b>" map[] a.gif image/gif  "GIF"`,
		},
		"HTML in two parts": {
			from + "Content-Type: multipart/mixed; boundary=a\n\n--a\nContent-Type: multipart/alternative; boundary=b\n\n--b\n\none\n--b\nContent-Type: text/html\n\n<b>one</b>\n--b--\n" +
				"--a\nContent-Type: text/html\n\n<b>two</b>\n--a--\n",
			[]string{"b@x.org"},
			`Alice <alice@example.com> [b@x.org] [] [] "" "" "" "<b>one</b><b>two</b>" map[]`,
		},
		"empty": {
			from + "\n", []string{"b@x.org"},
			`Alice <alice@example.com> [b@x.org] [] [] "" "" "\n" "" map[]`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			service, _, send := start(t, memory.New())
			if err := send(tt.raw, tt.to...); err != nil {
				t.Fatal(err)
			}
			sent, _ := service.Sent()
			m := sent[0]
			got := fmt.Sprintf("%s %v %v %v %q %q %q %q %v", m.From, m.To, m.CC, m.BCC, m.ReplyTo, m.Subject, m.Text, m.HTML, m.Headers)
			for _, a := range m.Attachments {
				got += fmt.Sprintf(" %s %s %s %q", a.Filename, a.ContentType, a.ContentID, a.Content)
			}
			if got != tt.want {
				t.Errorf("sent %s\nwant %s", got, tt.want)
			}
		})
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	service, _, send := start(t, memory.New())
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
		"no address":        {from + "\nHi", []string{"b@x.org", "b@x.org>, <c@x.org"}, outbound.InvalidRecipients},
		"left out":          {from + "To: b@x.org\nCc: c@x.org\n\nHi", one, outbound.HiddenRecipients},
		"signed":            {from + "Content-Type: multipart/signed; boundary=a\n\n--a\n\nHi\n--a\nContent-Type: application/pgp-signature\n\nx\n--a--\n", one, outbound.Unsendable},
		"damaged":           {from + "Content-Type: application/pdf\nContent-Transfer-Encoding: base64\n\n!!!\n", one, outbound.Unsendable},
		"too large":         {from + "Content-Type: application/pdf\n\n" + strings.Repeat("x", 31_000_000), one, outbound.TooLarge},
	} {
		var refusal *outbound.Refusal
		if err := send(tt.raw, tt.to...); !errors.As(err, &refusal) || refusal.Reason != tt.reason || refusal.Detail == "" {
			t.Errorf("%s: %v", name, err)
		}
	}
	if sent, attempts := service.Sent(); len(sent) != 0 || attempts != 0 {
		t.Errorf("Resend heard of %d messages in %d attempts", len(sent), attempts)
	}
}

func TestFailures(t *testing.T) {
	t.Parallel()
	const raw = "From: alice@example.com\nTo: b@x.org\n\nHi"
	for name, tt := range map[string]struct {
		status   int
		kind     string
		attempts int // until plume gives up
		reason   outbound.Reason
	}{
		"domain not verified": {403, "validation_error", 1, outbound.NotAllowed},
		"wrong key":           {401, "validation_error", 1, outbound.NotAllowed},
		"quota":               {429, "daily_quota_exceeded", 1, outbound.NotAllowed},
		"content":             {422, "invalid_attachment", 1, outbound.Unsendable},
		"too fast":            {429, "rate_limit_exceeded", 4, -1},
		"down":                {503, "service_unavailable", 4, -1},
		"still going on":      {409, "concurrent_idempotent_requests", 4, -1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			service, _, send := start(t, memory.New())
			service.Refuse(tt.status, tt.kind, "because")
			err := send(raw, "b@x.org")
			var refusal *outbound.Refusal
			if tt.reason < 0 && !errors.Is(err, outbound.ErrUnavailable) ||
				tt.reason >= 0 && (!errors.As(err, &refusal) || refusal.Reason != tt.reason || !strings.Contains(refusal.Detail, "because")) {
				t.Errorf("error = %v", err)
			}
			if _, attempts := service.Sent(); attempts != tt.attempts {
				t.Errorf("%d attempts, want %d", attempts, tt.attempts)
			}
		})
	}
}

// TestLostAnswer checks that nobody gets a message twice because plume didn't hear
// that it was sent.
func TestLostAnswer(t *testing.T) {
	t.Parallel()
	service, _, send := start(t, memory.New())
	const raw = "From: alice@example.com\nTo: b@x.org\n\nHi"
	// Resend sends the message, but the connection breaks.
	service.LoseAnswers(1)
	if err := send(raw, "b@x.org"); err != nil {
		t.Fatal(err)
	}
	if sent, attempts := service.Sent(); len(sent) != 1 || attempts != 2 {
		t.Errorf("sent %d messages in %d attempts", len(sent), attempts)
	}
	// Later, the user tries again.
	if err := send(raw, "b@x.org"); err != nil {
		t.Fatal(err)
	}
	if sent, _ := service.Sent(); len(sent) != 1 {
		t.Errorf("sent %d messages", len(sent))
	}
	if err := send(raw+"!", "b@x.org"); err != nil {
		t.Fatal(err)
	}
	if sent, _ := service.Sent(); len(sent) != 2 {
		t.Errorf("a changed message wasn't sent")
	}
}

// TestReply checks that a reply joins the conversation, although it refers to a
// message ID that Resend made up.
func TestReply(t *testing.T) { testservers.Each(t, testReply) }

func testReply(t *testing.T, backend store.Backend) {
	_, account, send := start(t, backend)
	mailboxes, _, err := account.Mailboxes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	const raw = "From: alice@example.com\nTo: b@x.org\nSubject: Lunch\nMessage-ID: <own@example.com>\n\nHi"
	sent, err := account.Add(t.Context(), store.NewEmail{Mailboxes: []store.MailboxID{mailboxes[0].ID}, Message: crlf(raw)})
	if err != nil {
		t.Fatal(err)
	}
	if err := send(raw, "b@x.org"); err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		reply, err := account.Deliver(t.Context(), store.Delivery{Message: crlf(fmt.Sprintf(
			"Message-ID: <%d@x.org>\nIn-Reply-To: <%s>\nSubject: Re: Lunch\n\nYes", i, testservers.MessageID("sent-0")))})
		if err != nil {
			t.Fatal(err)
		}
		if reply.Thread == sent.Thread {
			break
		}
		// The next try must not join this one.
		if _, err := account.Destroy(t.Context(), []store.EmailID{reply.ID}); err != nil {
			t.Fatal(err)
		}
		if i == 100 {
			t.Fatal("the reply is in another thread")
		}
		time.Sleep(100 * time.Millisecond)
	}
	after, _, err := account.Emails(t.Context(), []store.EmailID{sent.ID})
	if err != nil || !reflect.DeepEqual(after[0].Placements, sent.Placements) || after[0].Changed != sent.Changed {
		t.Errorf("the sent email changed: %+v, %v", after, err)
	}
}
