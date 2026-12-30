// Package smtpd receives mail over SMTP and delivers it to a store.
package smtpd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/emersion/go-smtp"

	"github.com/m0wfo/plume/internal/store"
)

// New creates an SMTP server that accepts mail only for mailboxes in st. It
// never relays.
func New(st *store.Store, hostname string, maxMessageBytes int64, log *slog.Logger) *smtp.Server {
	srv := smtp.NewServer(smtp.BackendFunc(func(c *smtp.Conn) (smtp.Session, error) {
		return &session{conn: c, store: st, hostname: hostname, log: log}, nil
	}))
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
	to   []string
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
	if s.store.Mailbox(to) == nil {
		return &smtp.SMTPError{
			Code:         550,
			EnhancedCode: smtp.EnhancedCode{5, 1, 1},
			Message:      "No such mailbox here",
		}
	}
	s.to = append(s.to, to)
	return nil
}

func (s *session) Data(r io.Reader) error {
	var raw bytes.Buffer
	s.writeTraceHeaders(&raw)
	if _, err := raw.ReadFrom(r); err != nil {
		return err
	}

	err := s.store.Deliver(s.to, raw.Bytes())
	if errors.Is(err, store.ErrMailboxFull) {
		return &smtp.SMTPError{
			Code:         452,
			EnhancedCode: smtp.EnhancedCode{4, 2, 2},
			Message:      "Mailbox full",
		}
	} else if err != nil {
		return err
	}
	s.log.Info("message delivered", "from", s.from, "to", s.to, "bytes", raw.Len())
	return nil
}

// writeTraceHeaders writes the headers that RFC 5321 section 4.4 requires on
// final delivery.
func (s *session) writeTraceHeaders(w io.Writer) {
	host, _, err := net.SplitHostPort(s.conn.Conn().RemoteAddr().String())
	if err != nil {
		host = "unknown"
	}
	fmt.Fprintf(w, "Return-Path: <%s>\r\n", stripControl(s.from))
	fmt.Fprintf(w, "Received: from %s ([%s])\r\n\tby %s with ESMTP; %s\r\n",
		stripControl(s.conn.Hostname()), host, s.hostname, time.Now().Format(time.RFC1123Z))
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
