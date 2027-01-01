// Package smtpd receives mail over SMTP and delivers it to a store. A second server
// takes mail from the users' mail apps, and sends it.
package smtpd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-smtp"

	"github.com/m0wfo/plume/internal/store"
)

// New creates an SMTP server that accepts mail only for accounts in st. It
// never relays.
func New(st *store.Store, hostname string, maxMessageBytes int64, log *slog.Logger) *smtp.Server {
	return newServer(func(c *smtp.Conn) (smtp.Session, error) {
		return &session{conn: c, store: st, hostname: hostname, log: log}, nil
	}, hostname, maxMessageBytes, log)
}

func newServer(newSession smtp.BackendFunc, hostname string, maxMessageBytes int64, log *slog.Logger) *smtp.Server {
	srv := smtp.NewServer(newSession)
	srv.Domain = hostname
	srv.MaxMessageBytes = maxMessageBytes
	srv.MaxRecipients = 100
	srv.ReadTimeout = 5 * time.Minute
	srv.WriteTimeout = 5 * time.Minute
	srv.ErrorLog = slog.NewLogLogger(log.Handler(), slog.LevelError)
	return srv
}

type session struct {
	conn     *smtp.Conn
	store    *store.Store
	hostname string
	log      *slog.Logger

	from string
	to   []store.AccountID
}

func (s *session) Reset() {
	s.from, s.to = "", nil
}

func (s *session) Logout() error { return nil }

func (s *session) Mail(from string, _ *smtp.MailOptions) error {
	s.from = from
	return nil
}

func (s *session) Rcpt(to string, _ *smtp.RcptOptions) error {
	id, err := s.store.ByAddress(context.Background(), to)
	if errors.Is(err, store.ErrNoAccount) {
		return &smtp.SMTPError{
			Code:         550,
			EnhancedCode: smtp.EnhancedCode{5, 1, 1},
			Message:      "No such mailbox here",
		}
	} else if errors.Is(err, store.ErrDisabled) {
		// Not a permanent error, in case the user was removed by mistake.
		s.log.Info("recipient disabled", "to", to)
		return errTryLater
	} else if err != nil {
		s.log.Error("can't look up a recipient", "to", to, "err", err)
		return errTryLater
	}
	if !slices.Contains(s.to, id) {
		s.to = append(s.to, id)
	}
	return nil
}

// Data delivers to one account at a time. If any of them fails, the sender has to
// send the message to all of them again, and the store recognises it in those that
// already have it.
func (s *session) Data(r io.Reader) error {
	message, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	delivery := store.Delivery{Sender: s.from, Trace: s.traceHeaders(), Message: message}

	var failure error
	for _, id := range s.to {
		err := s.deliver(id, delivery)
		switch {
		case err == nil:
			s.log.Info("message delivered", "from", s.from, "account", id, "bytes", len(message))
		case errors.Is(err, store.ErrAccountFull):
			s.log.Warn("account full", "from", s.from, "account", id, "bytes", len(message))
			failure = &smtp.SMTPError{
				Code:         452,
				EnhancedCode: smtp.EnhancedCode{4, 2, 2},
				Message:      "Mailbox full",
			}
		default:
			s.log.Error("can't deliver a message", "from", s.from, "account", id, "err", err)
			failure = errTryLater
		}
	}
	return failure
}

func (s *session) deliver(id store.AccountID, delivery store.Delivery) error {
	ctx := context.Background()
	account, err := s.store.Open(ctx, id)
	if err != nil {
		return err
	}
	_, err = account.Deliver(ctx, delivery)
	return err
}

var errTryLater = &smtp.SMTPError{
	Code:         451,
	EnhancedCode: smtp.EnhancedCode{4, 3, 0},
	Message:      "Can't deliver this now, try again later",
}

// traceHeaders returns the headers that RFC 5321 section 4.4 requires on final
// delivery.
func (s *session) traceHeaders() []byte {
	host, _, err := net.SplitHostPort(s.conn.Conn().RemoteAddr().String())
	if err != nil {
		host = "unknown"
	}
	return fmt.Appendf(nil, "Return-Path: <%s>\r\nReceived: from %s ([%s])\r\n\tby %s with ESMTP; %s\r\n",
		stripControl(s.from), stripControl(s.conn.Hostname()), host, s.hostname, time.Now().Format(time.RFC1123Z))
}

// stripControl keeps text sent by the client from adding header lines.
func stripControl(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, s)
}
