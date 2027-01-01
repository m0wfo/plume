package smtpd_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"github.com/m0wfo/plume/internal/auth"
	"github.com/m0wfo/plume/internal/outbound"
	"github.com/m0wfo/plume/internal/smtpd"
	"github.com/m0wfo/plume/internal/store"
	"github.com/m0wfo/plume/internal/testservers"
)

const alice = "alice@example.com"

// authenticator lets a password in as long as allowed returns no error.
type authenticator struct {
	*store.Store
	allowed func(password string) error
}

func (a authenticator) Check(ctx context.Context, address, password string, _ netip.Addr) (store.AccountID, time.Time, error) {
	if err := a.allowed(password); err != nil {
		return "", time.Time{}, err
	}
	id, err := a.ByAddress(ctx, address)
	return id, time.Now(), err // check again at once
}

func TestSubmission(t *testing.T) { testservers.Each(t, testSubmission) }

func testSubmission(t *testing.T, backend store.Backend) {
	log := slog.New(slog.DiscardHandler)
	st := store.New(backend, 1<<20)
	if _, err := st.AddAccount(t.Context(), alice, store.Login{}); err != nil {
		t.Fatal(err)
	}
	service := testservers.NewResend(t)
	sender := outbound.New(service.Client(), log)
	t.Cleanup(sender.Close)
	password := "secret"
	check := func(got string) error {
		if got == "down" {
			return auth.ErrUnavailable
		} else if got != password {
			return auth.ErrRefused
		}
		return nil
	}
	srv := smtpd.NewSubmission(st, authenticator{st, check}, sender, "localhost", 1<<20, log)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	dial := func() *smtp.Client {
		t.Helper()
		c, err := smtp.Dial(l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	wantCode := func(what string, err error, code int) {
		t.Helper()
		var failure *smtp.SMTPError
		if !errors.As(err, &failure) || failure.Code != code {
			t.Errorf("%s: %v, want code %d", what, err, code)
		}
	}

	// Nobody can send without the right password.
	c := dial()
	wantCode("no password", c.Mail(alice, nil), 530)
	wantCode("wrong password", c.Auth(sasl.NewPlainClient("", alice, "wrong")), 535)
	wantCode("still no password", c.Mail(alice, nil), 530)
	wantCode("provider down", c.Auth(sasl.NewPlainClient("", alice, "down")), 454)
	wantCode("for someone else", c.Auth(sasl.NewPlainClient("bob@example.com", alice, "secret")), 535)
	if err := c.Auth(sasl.NewPlainClient("", alice, "secret")); err != nil {
		t.Fatal(err)
	}

	send := func(raw string, to ...string) error {
		return c.SendMail(alice, to, strings.NewReader(strings.ReplaceAll(raw, "\n", "\r\n")))
	}
	const raw = "From: alice@example.com\nTo: b@x.org\nMessage-ID: <1@example.com>\nSubject: Hi\n\nHello\n"
	for range 2 { // the app didn't get the first answer
		if err := send(raw, "b@x.org", "c@x.org"); err != nil {
			t.Fatal(err)
		}
	}
	sent, _ := service.Sent()
	if len(sent) != 1 || sent[0].To[0] != "b@x.org" || sent[0].BCC[0] != "c@x.org" || sent[0].Text != "Hello\n" {
		t.Errorf("sent %+v", sent)
	}
	// Scripts send the same message several times on purpose, and leave out the ID.
	for range 2 {
		if err := send("From: alice@example.com\n\nbackup done\n", "b@x.org"); err != nil {
			t.Fatal(err)
		}
	}
	if sent, _ := service.Sent(); len(sent) != 3 {
		t.Errorf("sent %d messages, want 3", len(sent))
	}

	wantCode("from someone else", send("From: bob@example.com\nTo: b@x.org\n\nHi\n", "b@x.org"), 554)
	wantCode("no address", send(raw, "b..c@x.org"), 553)
	c.Reset()
	service.Refuse(422, "validation_error", "Bad\r\n250 é")
	wantCode("refused", send(raw, "b@x.org"), 554)
	service.Refuse(503, "service_unavailable", "down")
	wantCode("Resend is down", send(raw, "b@x.org"), 451)
	service.Fail(nil)

	// A deleted app password stops working on open connections too.
	password = "new"
	wantCode("deleted password", c.Mail(alice, nil), 535)
}
