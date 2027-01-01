package smtpd

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"github.com/m0wfo/plume/internal/auth"
	"github.com/m0wfo/plume/internal/outbound"
	"github.com/m0wfo/plume/internal/store"
)

// Authenticator checks someone's password, as auth.Checker does. It must be checked
// again at the returned time.
type Authenticator interface {
	Check(ctx context.Context, address, password string, from netip.Addr) (id store.AccountID, again time.Time, err error)
}

// Sender sends messages, as outbound.Sender does.
type Sender interface {
	Send(ctx context.Context, account *store.Account, address string, raw []byte, recipients []string) error
}

// NewSubmission creates an SMTP server through which the users' mail apps send mail.
// Passwords are accepted without TLS.
func NewSubmission(st *store.Store, authenticator Authenticator, sender Sender, hostname string, maxMessageBytes int64, log *slog.Logger) *smtp.Server {
	srv := newServer(func(c *smtp.Conn) (smtp.Session, error) {
		return &submission{conn: c, store: st, authenticator: authenticator, sender: sender, log: log}, nil
	}, hostname, maxMessageBytes, log)
	srv.MaxRecipients = outbound.MaxRecipients
	srv.AllowInsecureAuth = true
	return srv
}

// submission is a connection of a mail app.
type submission struct {
	conn          *smtp.Conn
	store         *store.Store
	authenticator Authenticator
	sender        Sender
	log           *slog.Logger

	// check repeats the sign-in, which must happen at the time again. It is nil until
	// the user has signed in.
	check func() error
	again time.Time
	id    store.AccountID

	to []string
}

var _ smtp.AuthSession = (*submission)(nil)

var (
	errCannotSignIn = &smtp.SMTPError{
		Code:         454,
		EnhancedCode: smtp.EnhancedCode{4, 7, 0},
		Message:      "Can't sign you in now, try again later",
	}
	errSignInFirst = &smtp.SMTPError{
		Code:         530,
		EnhancedCode: smtp.EnhancedCode{5, 7, 0},
		Message:      "Sign in first",
	}
)

func (s *submission) AuthMechanisms() []string { return []string{sasl.Plain} }

func (s *submission) Auth(mechanism string) (sasl.Server, error) {
	if mechanism != sasl.Plain {
		return nil, smtp.ErrAuthUnknownMechanism
	}
	return sasl.NewPlainServer(func(identity, username, password string) error {
		if identity != "" && !strings.EqualFold(identity, username) {
			return smtp.ErrAuthFailed
		}
		var from netip.Addr
		if addr, ok := s.conn.Conn().RemoteAddr().(*net.TCPAddr); ok {
			from = addr.AddrPort().Addr().Unmap()
		}
		check := func() (err error) {
			s.id, s.again, err = s.authenticator.Check(context.Background(), username, password, from)
			if errors.Is(err, auth.ErrRefused) {
				return smtp.ErrAuthFailed
			} else if err != nil {
				return errCannotSignIn // or mail apps would ask for a new password
			}
			return nil
		}
		if err := check(); err != nil {
			return err
		}
		s.check = check
		return nil
	}), nil
}

func (s *submission) Reset()        { s.to = nil }
func (s *submission) Logout() error { return nil }

// Mail ignores the sender. Bounces go to the user's own address, whatever the app
// says. The From field is checked later.
func (s *submission) Mail(string, *smtp.MailOptions) error {
	if s.check == nil {
		return errSignInFirst
	}
	if time.Now().Before(s.again) {
		return nil
	}
	return s.check()
}

func (s *submission) Rcpt(to string, _ *smtp.RcptOptions) error {
	if !outbound.ValidAddress(to) {
		return &smtp.SMTPError{Code: 553, EnhancedCode: smtp.EnhancedCode{5, 1, 3}, Message: "Not an email address"}
	}
	s.to = append(s.to, to)
	return nil
}

func (s *submission) Data(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	// The app may be gone before the message is sent, and it is sent all the same.
	ctx := context.Background()
	account, err := s.store.Open(ctx, s.id)
	if err != nil {
		s.log.Error("can't open an account", "account", s.id, "err", err)
		return errTryLater
	}
	address, err := s.store.Address(ctx, s.id)
	if err != nil {
		s.log.Error("can't look up an address", "account", s.id, "err", err)
		return errTryLater
	}
	err = s.sender.Send(ctx, account, address, raw, s.to)
	var failure *outbound.Error
	if err == nil {
		return nil
	} else if !errors.As(err, &failure) {
		s.log.Error("can't send a message", "account", s.id, "err", err)
		return errTryLater
	}
	answer := &smtp.SMTPError{Code: 554, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: oneLine(failure.Detail)}
	switch failure.Reason {
	case outbound.Unavailable:
		answer.Code, answer.EnhancedCode = 451, smtp.EnhancedCode{4, 4, 0}
	case outbound.Uncertain:
		// A permanent error, or some apps would send the message again by themselves.
		answer.EnhancedCode = smtp.EnhancedCode{5, 4, 0}
	case outbound.NoRecipients, outbound.InvalidRecipients:
		answer.EnhancedCode = smtp.EnhancedCode{5, 1, 1}
	case outbound.TooLarge:
		answer.Code, answer.EnhancedCode = 552, smtp.EnhancedCode{5, 3, 4}
	}
	return answer
}

// oneLine returns text that fits in an SMTP response.
func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if r > '~' {
			return '?'
		}
		return r
	}, stripControl(s))
	return s[:min(len(s), 400)]
}
