// Package outbound sends mail to other people through an SMTP relay, such as
// Amazon SES.
package outbound

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"github.com/m0wfo/plume/internal/message"
	"github.com/m0wfo/plume/internal/store"
)

// Limits of Amazon SES.
const (
	// MaxRecipients is how many people one message can go to.
	MaxRecipients = 50
	// MaxMessageBytes is the largest message.
	MaxMessageBytes = 40_000_000
)

const (
	// sendTimeout limits one call of Send, with all its attempts.
	sendTimeout = 45 * time.Second
	dialTimeout = 10 * time.Second
	maxAttempts = 4
	firstRetry  = 500 * time.Millisecond
)

// Reason says what kind of problem an Error is about.
type Reason int

const (
	Unavailable       Reason = iota // trying again later may help
	Uncertain                       // the message may have been sent
	ForbiddenFrom                   // it is not from the user
	NoRecipients                    //
	TooManyRecipients               // more than MaxRecipients
	InvalidRecipients               // see Error.Addresses
	TooLarge                        // more than MaxMessageBytes
	Rejected                        // the relay doesn't want this message, or any
)

// Error says why a message wasn't sent. Unless the reason is Uncertain, nobody got
// it.
type Error struct {
	Reason    Reason
	Detail    string // for the user
	Addresses []string
}

func (e *Error) Error() string { return e.Detail }

func fail(reason Reason, format string, args ...any) *Error {
	return &Error{Reason: reason, Detail: fmt.Sprintf(format, args...)}
}

// Config says which relay to use.
type Config struct {
	Addr               string // host and port. The server has to support STARTTLS
	Username, Password string

	// TLS and Dial are for tests. By default, the relay's certificate has to be valid
	// for the host in Addr.
	TLS  *tls.Config
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Sender sends messages.
type Sender struct {
	config Config
	host   string
	log    *slog.Logger

	ctx    context.Context
	stop   context.CancelFunc
	noting sync.WaitGroup
}

// New creates a Sender. It doesn't connect yet, so that plume can start while the
// relay is down. Call Close when done.
func New(config Config, log *slog.Logger) (*Sender, error) {
	host, port, err := net.SplitHostPort(config.Addr)
	if err != nil {
		return nil, err
	}
	if port == "465" || port == "2465" {
		return nil, fmt.Errorf("port %s is for TLS from the start, but plume uses STARTTLS: try port 587", port)
	}
	if host == "" || config.Username == "" || config.Password == "" {
		return nil, errors.New("the host, username and password of the SMTP relay are required")
	}
	if config.Dial == nil {
		config.Dial = (&net.Dialer{Timeout: dialTimeout}).DialContext
	}
	config.TLS = config.TLS.Clone()
	if config.TLS == nil {
		config.TLS = &tls.Config{}
	}
	config.TLS.ServerName = host
	ctx, stop := context.WithCancel(context.Background())
	return &Sender{config: config, host: host, log: log, ctx: ctx, stop: stop}, nil
}

// Close stops what goes on in the background.
func (s *Sender) Close() {
	s.stop()
	s.noting.Wait()
}

// ValidAddress reports whether mail can be sent to an address.
func ValidAddress(address string) bool {
	parsed, err := mail.ParseAddress(address)
	return err == nil && parsed.Name == "" && parsed.Address == address &&
		!strings.ContainsFunc(address, func(r rune) bool { return r <= ' ' || r > '~' })
}

// Send sends a message from the address of an account to recipients, whether or not
// its header names them. It returns when the relay has accepted the message, or an
// *Error. Calling it again sends the message again.
func (s *Sender) Send(ctx context.Context, account *store.Account, address string, raw []byte, recipients []string) error {
	header, body := message.SplitHeader(raw)
	recipients, err := check(header, address, recipients)
	if err != nil {
		return err
	}
	data := prepare(header, body)
	if len(data) > MaxMessageBytes {
		return fail(TooLarge, "The message is too large to send")
	}

	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	wait := firstRetry
	for attempt := 1; ; attempt++ {
		answer, err := s.try(ctx, address, recipients, data)
		if err == nil {
			s.log.Info("message sent", "from", address, "recipients", len(recipients), "bytes", len(data), "answer", answer)
			s.noteMessageID(ctx, account, header, answer)
			return nil
		}
		s.log.Warn("can't send a message", "from", address, "attempt", attempt, "err", err)
		failure := explain(err)
		if failure.Reason != Unavailable || attempt == maxAttempts {
			return failure
		}
		select {
		case <-time.After(wait):
			wait *= 2
		case <-ctx.Done():
			return failure
		}
	}
}

// check returns the recipients, each once.
func check(header message.Header, address string, recipients []string) ([]string, error) {
	from := header.All("From")
	if len(from) != 1 {
		return nil, fail(ForbiddenFrom, "The message has to have one From field")
	}
	if senders := message.Addresses(from[0]); len(senders) != 1 || !strings.EqualFold(senders[0].Email, address) {
		return nil, fail(ForbiddenFrom, "The message has to be from %s", address)
	}
	var unique, invalid []string
	for _, r := range recipients {
		if !ValidAddress(r) {
			invalid = append(invalid, r)
		} else if !slices.ContainsFunc(unique, func(other string) bool { return strings.EqualFold(r, other) }) {
			unique = append(unique, r)
		}
	}
	switch {
	case len(invalid) > 0:
		failure := fail(InvalidRecipients, "Can't send to these addresses: %s", strings.Join(invalid, ", "))
		failure.Addresses = invalid
		return nil, failure
	case len(unique) == 0:
		return nil, fail(NoRecipients, "The message has no recipients")
	case len(unique) > MaxRecipients:
		return nil, fail(TooManyRecipients, "A message can have at most %d recipients", MaxRecipients)
	}
	return unique, nil
}

// droppedFields are the header fields that recipients must not see, or that would
// let a user pass for someone else or change how SES works. A name that ends with -
// stands for all that begin with it.
var droppedFields = []string{"bcc", "resent-", "return-path", "sender", "x-ses-", "fcc", "x-identity-key", "x-account-key", "x-mozilla-"}

// prepare returns the message as it goes out. The body stays exactly as it is, so
// that signatures in it remain valid.
func prepare(header message.Header, body []byte) []byte {
	var out bytes.Buffer
	for _, field := range header {
		lower := strings.ToLower(field.Name)
		if !slices.ContainsFunc(droppedFields, func(name string) bool {
			return lower == name || strings.HasSuffix(name, "-") && strings.HasPrefix(lower, name)
		}) {
			out.WriteString(field.Name + ":" + field.Value + "\r\n")
		}
	}
	out.WriteString("\r\n")
	out.Write(body)
	return out.Bytes()
}

// errNoAnswer means that the connection broke after the whole message was sent.
var errNoAnswer = errors.New("no answer to the message")

// rejectedRecipient is the answer to a RCPT command.
type rejectedRecipient struct {
	address string
	error
}

func (r rejectedRecipient) Unwrap() error { return r.error }

// try sends the message once. It returns what the relay answered.
func (s *Sender) try(ctx context.Context, from string, recipients []string, data []byte) (answer string, err error) {
	conn, err := s.config.Dial(ctx, "tcp", s.config.Addr)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()

	// This fails if the server doesn't offer STARTTLS, so the password never crosses
	// the network in the clear.
	c, err := smtp.NewClientStartTLS(conn, s.config.TLS)
	if err != nil {
		return "", err
	}
	if err := c.Auth(sasl.NewPlainClient("", s.config.Username, s.config.Password)); err != nil {
		return "", fmt.Errorf("sign-in at the relay: %w", err)
	}
	if err := c.Mail(from, &smtp.MailOptions{Size: int64(len(data))}); err != nil {
		return "", err
	}
	for _, to := range recipients {
		if err := c.Rcpt(to, nil); err != nil {
			return "", rejectedRecipient{to, err}
		}
	}
	w, err := c.Data()
	if err != nil {
		return "", err
	}
	if _, err := w.Write(data); err != nil {
		return "", err // the message has no end, so the relay drops it
	}
	response, err := w.CloseWithResponse()
	if err != nil {
		if rejected := (*smtp.SMTPError)(nil); errors.As(err, &rejected) {
			return "", err
		}
		return "", errors.Join(errNoAnswer, err)
	}
	_ = c.Quit()
	return response.StatusText, nil
}

// explain turns an error of try into one for the user.
func explain(err error) *Error {
	if errors.Is(err, errNoAnswer) {
		return fail(Uncertain, "The connection broke while the message was being sent, so it may or may not have been sent")
	}
	var answer *smtp.SMTPError
	if !errors.As(err, &answer) {
		return fail(Unavailable, "Can't reach the sending service now, try again later")
	}
	if answer.Code < 500 {
		return fail(Unavailable, "The sending service can't take the message now, try again later: %s", answer.Message)
	}
	var recipient rejectedRecipient
	switch {
	case errors.As(err, &recipient):
		failure := fail(InvalidRecipients, "Can't send to %s: %s", recipient.address, answer.Message)
		failure.Addresses = []string{recipient.address}
		return failure
	case answer.Code == 552:
		return fail(TooLarge, "The message is too large to send")
	}
	return fail(Rejected, "The sending service refused the message: %s", answer.Message)
}

var (
	sesHost   = regexp.MustCompile(`^email-smtp(?:-fips)?\.([a-z0-9-]+)\.(?:amazonaws\.com|api\.aws)$`)
	sesAnswer = regexp.MustCompile(`^Ok ([0-9A-Za-z-]+)$`)
)

// sentMessageID returns the message ID that recipients see. SES replaces the one in
// the message with its own, which is made from its answer and the region. It returns
// "" for other relays, because they keep the message ID.
func (s *Sender) sentMessageID(answer string) string {
	host, id := sesHost.FindStringSubmatch(s.host), sesAnswer.FindStringSubmatch(answer)
	if host == nil || id == nil {
		return ""
	}
	region := host[1]
	if region == "us-east-1" {
		region = "email"
	}
	return id[1] + "@" + region + ".amazonses.com"
}

// noteAfter is when to look for the sender's copy again, because a mail app may save
// it only after sending.
var noteAfter = []time.Duration{time.Second, 10 * time.Second, time.Minute, 5 * time.Minute}

// noteMessageID makes replies join the thread of the sender's copy, although they
// refer to a message ID that the copy doesn't have.
func (s *Sender) noteMessageID(ctx context.Context, account *store.Account, header message.Header, answer string) {
	value, _ := header.Last("Message-ID")
	own, sent := message.MessageIDs(value), s.sentMessageID(answer)
	if len(own) == 0 || sent == "" {
		return
	}
	note := func(ctx context.Context) bool {
		found, err := account.AddMessageID(ctx, own[0], sent)
		if err != nil && ctx.Err() == nil {
			s.log.Warn("can't note the message ID of a sent message", "err", err)
		}
		return found && err == nil
	}
	if note(ctx) {
		return
	}
	s.noting.Go(func() {
		for _, wait := range noteAfter {
			select {
			case <-time.After(wait):
			case <-s.ctx.Done():
				return
			}
			if note(s.ctx) {
				return
			}
		}
	})
}
