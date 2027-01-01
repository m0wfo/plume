// Package outbound sends mail to other people through Resend.
package outbound

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/resend/resend-go/v4"

	"github.com/m0wfo/plume/internal/message"
	"github.com/m0wfo/plume/internal/store"
)

const (
	// MaxRecipients is how many people one message can go to.
	MaxRecipients = 50
	// maxRequestBytes is the most that Resend accepts, with attachments in base64.
	maxRequestBytes = 40_000_000
	// MaxMessageBytes is about the largest message that fits in a request.
	MaxMessageBytes = maxRequestBytes / 4 * 3

	// sendTimeout limits one call of Send, with all its attempts.
	sendTimeout = 45 * time.Second
	maxAttempts = 4
	firstRetry  = 500 * time.Millisecond
)

// ErrUnavailable means that Resend didn't confirm the message. It may have been
// sent all the same.
var ErrUnavailable = errors.New("can't reach the sending service now")

// Reason says what kind of problem a Refusal is about.
type Reason int

const (
	Unsendable        Reason = iota // something in the message
	ForbiddenFrom                   // it is not from the user
	NoRecipients                    //
	TooManyRecipients               // more than MaxRecipients
	InvalidRecipients               // see Refusal.Addresses
	HiddenRecipients                // To or Cc names someone who wouldn't get it
	TooLarge                        //
	NotAllowed                      // Resend doesn't let plume send this, or anything
)

// Refusal is an error that trying again doesn't solve. Nothing was sent.
type Refusal struct {
	Reason    Reason
	Detail    string // for the user
	Addresses []string
}

func (r *Refusal) Error() string { return r.Detail }

func refuse(reason Reason, format string, args ...any) *Refusal {
	return &Refusal{Reason: reason, Detail: fmt.Sprintf(format, args...)}
}

// Message is a message to send.
type Message struct {
	Raw        []byte
	Recipients []string // everyone who gets it, whether or not the header names them
	// ID tells apart messages that happen to be the same. Sending a message with the
	// same ID and recipients again within a day succeeds without sending it twice.
	ID string
}

// Sender sends messages.
type Sender struct {
	client *resend.Client
	log    *slog.Logger

	ctx        context.Context
	stop       context.CancelFunc
	learning   sync.WaitGroup
	restricted sync.Once
}

// New creates a Sender. Call Close when done.
func New(client *resend.Client, log *slog.Logger) *Sender {
	ctx, stop := context.WithCancel(context.Background())
	return &Sender{client: client, log: log, ctx: ctx, stop: stop}
}

// Close stops what goes on in the background.
func (s *Sender) Close() {
	s.stop()
	s.learning.Wait()
}

// Send sends a message from the address of an account. It returns when Resend has
// accepted the message. Otherwise the error is a *Refusal or ErrUnavailable.
func (s *Sender) Send(ctx context.Context, account *store.Account, address string, m Message) error {
	parsed := message.Parse(m.Raw)
	req, err := newRequest(parsed, address, m.Recipients)
	if err != nil {
		return err
	}
	content, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if len(content) > maxRequestBytes {
		return refuse(TooLarge, "The message is too large to send")
	}
	// Resend refuses a key that comes back with other content, so the content is part
	// of it.
	hash := sha256.New()
	for _, part := range [][]byte{[]byte(address), []byte(m.ID), content} {
		sum := sha256.Sum256(part)
		hash.Write(sum[:])
	}
	options := &resend.SendEmailOptions{IdempotencyKey: "plume-" + hex.EncodeToString(hash.Sum(nil))}

	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	wait := firstRetry
	for attempt := 1; ; attempt++ {
		sent, err := s.client.Emails.SendWithOptions(ctx, req, options)
		if err == nil {
			s.log.Info("message sent", "from", address, "recipients", len(m.Recipients), "bytes", len(m.Raw), "resend", sent.Id)
			if ids := store.ParseEnvelope(parsed).MessageID; len(ids) > 0 {
				s.learning.Go(func() { s.learnMessageID(account, ids[0], sent.Id) })
			}
			return nil
		}
		refusal, retryAfter := explain(err)
		if refusal != nil {
			s.log.Error("Resend refused a message", "from", address, "err", err)
			return refusal
		}
		s.log.Warn("can't send a message", "from", address, "attempt", attempt, "err", err)
		if attempt == maxAttempts {
			return ErrUnavailable
		}
		select {
		case <-time.After(max(wait, retryAfter)):
			wait *= 2
		case <-ctx.Done():
			return ErrUnavailable
		}
	}
}

// explain returns a refusal if Resend's answer is final. Otherwise it returns how
// long Resend wants plume to wait, if it says so.
func explain(err error) (*Refusal, time.Duration) {
	var limit *resend.RateLimitError
	if errors.As(err, &limit) {
		if strings.HasSuffix(limit.Name, "_quota_exceeded") {
			return refuse(NotAllowed, "The sending quota is used up: %s", limit.Message), 0
		}
		seconds, _ := strconv.Atoi(limit.RetryAfter)
		return nil, time.Duration(seconds) * time.Second
	}
	var failure *resend.ResendError
	if !errors.As(err, &failure) {
		return nil, 0 // the network
	}
	switch status := failure.StatusCode; {
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		// The key doesn't work, or the domain isn't verified.
		return refuse(NotAllowed, "The sending service doesn't allow this: %s", failure.Message), 0
	case status == http.StatusConflict, status == http.StatusRequestTimeout, status >= 500:
		// A conflict is an earlier attempt that is still going on.
		return nil, 0
	}
	return refuse(Unsendable, "The sending service refused the message: %s", failure.Message), 0
}

// learnAfter is when to ask for the message ID. Resend may not have it at once, and
// a mail app may save its copy of the message only later.
var learnAfter = []time.Duration{time.Second, 10 * time.Second, time.Minute, 5 * time.Minute}

// learnMessageID finds out which message ID the recipients see, because Resend
// replaces the one that plume has. Replies refer to that, and would otherwise start
// a new thread. If it fails, nothing else is lost.
func (s *Sender) learnMessageID(account *store.Account, own, resendID string) {
	var err error
	seen := ""
	for _, wait := range learnAfter {
		select {
		case <-time.After(wait):
		case <-s.ctx.Done():
			return
		}
		if seen == "" {
			var email *resend.Email
			if email, err = s.client.Emails.GetWithContext(s.ctx, resendID); err != nil {
				var failure *resend.ResendError
				if errors.As(err, &failure) && (failure.StatusCode == http.StatusUnauthorized || failure.StatusCode == http.StatusForbidden) {
					s.restricted.Do(func() {
						s.log.Warn("replies to new conversations will start another one, because the Resend API key can't read sent mail: use one with full access", "err", err)
					})
					return
				}
				continue
			}
			ids := message.MessageIDs(email.MessageId)
			if len(ids) == 0 {
				continue
			}
			seen = ids[0]
		}
		if seen == own {
			return
		}
		var found bool
		if found, err = account.AddMessageID(s.ctx, own, seen); err == nil && found {
			return
		}
	}
	// Without an error, the user has kept no copy.
	if err != nil && s.ctx.Err() == nil {
		s.log.Warn("can't find out the message ID of a sent message", "resend", resendID, "err", err)
	}
}
