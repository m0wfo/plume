package testservers

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/resend/resend-go/v4"
)

// Resend stands in for the sending service. It behaves as its documentation says,
// and sends nothing.
type Resend struct {
	URL string

	mu   sync.Mutex
	sent []SentMail
	keys map[string]int // indexes in sent, by idempotency key
	fail func(w http.ResponseWriter, attempt int) bool
	// attempts counts requests to send, including those that failed.
	attempts int
	lose     int // how many answers to lose
	held     chan struct{}
}

// SentMail is a message that would have been sent.
type SentMail struct {
	From        string            `json:"from"`
	To          []string          `json:"to"`
	CC          []string          `json:"cc"`
	BCC         []string          `json:"bcc"`
	ReplyTo     string            `json:"reply_to"`
	Subject     string            `json:"subject"`
	Text        string            `json:"text"`
	HTML        string            `json:"html"`
	Headers     map[string]string `json:"headers"`
	Attachments []struct {
		Content     []byte `json:"content"`
		Filename    string `json:"filename"`
		ContentType string `json:"content_type"`
		ContentID   string `json:"content_id"`
	} `json:"attachments"`

	body string
}

// NewResend starts a stand-in that runs until the test ends.
func NewResend(t *testing.T) *Resend {
	r := &Resend{keys: make(map[string]int)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /emails", r.serveSend)
	mux.HandleFunc("GET /emails/{id}", func(w http.ResponseWriter, req *http.Request) {
		answer(w, http.StatusOK, map[string]any{"id": req.PathValue("id"), "message_id": "<" + MessageID(req.PathValue("id")) + ">"})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	r.URL = server.URL + "/"
	return r
}

// MessageID returns the message ID that recipients see. The first message has the
// ID "sent-0", and so on.
func MessageID(id string) string { return id + "@resend.example" }

// Client returns a client that uses the stand-in.
func (r *Resend) Client() *resend.Client {
	c := resend.NewClient("re_test")
	c.BaseURL, _ = url.Parse(r.URL)
	return c
}

// Fail makes requests to send fail if fn answers them. Attempts count from 1.
func (r *Resend) Fail(fn func(w http.ResponseWriter, attempt int) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fail, r.attempts, r.held = fn, 0, nil
}

// Refuse makes all requests to send fail with an error.
func (r *Resend) Refuse(status int, name, message string) {
	r.Fail(func(w http.ResponseWriter, _ int) bool {
		answer(w, status, map[string]any{"statusCode": status, "name": name, "message": message})
		return true
	})
}

// LoseAnswers breaks the next connections after the message has been sent.
func (r *Resend) LoseAnswers(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lose = n
}

// HoldAnswers sends the next messages without answering, and reports each on the
// channel. Call Fail to go back to normal.
func (r *Resend) HoldAnswers() (accepted <-chan struct{}) {
	ch := make(chan struct{}, 100)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held = ch
	return ch
}

// Sent returns what has been sent, and how many attempts there were since the last
// call of Fail or Refuse.
func (r *Resend) Sent() ([]SentMail, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.sent), r.attempts
}

func answer(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (r *Resend) serveSend(w http.ResponseWriter, req *http.Request) {
	var body strings.Builder
	var mail SentMail
	key := req.Header.Get("Idempotency-Key")
	err := json.NewDecoder(io.TeeReader(req.Body, &body)).Decode(&mail)
	if err != nil || req.Header.Get("Authorization") == "" || key == "" || len(key) > 256 ||
		len(mail.To) == 0 || len(mail.To) > 50 || mail.Text == "" && mail.HTML == "" {
		answer(w, http.StatusUnprocessableEntity, map[string]any{"name": "validation_error", "message": "not what Resend documents"})
		return
	}
	mail.body = body.String()

	r.mu.Lock()
	r.attempts++
	attempt, fail := r.attempts, r.fail
	r.mu.Unlock()
	if fail != nil && fail(w, attempt) {
		return
	}

	r.mu.Lock()
	i, repeated := r.keys[key]
	if !repeated {
		i = len(r.sent)
		r.keys[key] = i
		r.sent = append(r.sent, mail)
	}
	same := r.sent[i].body == mail.body
	lose, held := r.lose > 0, r.held
	if lose {
		r.lose--
	}
	r.mu.Unlock()
	if held != nil {
		held <- struct{}{}
		<-req.Context().Done() // plume is gone
	}
	if lose {
		panic(http.ErrAbortHandler)
	}
	if !same {
		answer(w, http.StatusConflict, map[string]any{"name": "invalid_idempotent_request", "message": "same key, other content"})
		return
	}
	answer(w, http.StatusOK, map[string]any{"id": fmt.Sprint("sent-", i)})
}
