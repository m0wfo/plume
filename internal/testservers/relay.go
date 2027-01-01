package testservers

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

// What the relay accepts.
const (
	RelayUsername = "relay-user"
	RelayPassword = "relay-password"
)

// RelayHost is another name that the relay's certificate is valid for.
const RelayHost = "email-smtp.eu-west-1.amazonaws.com"

// Relay stands in for Amazon SES. It is a real SMTP server that needs STARTTLS and a
// password, and answers as the SES documentation says. It sends nothing.
type Relay struct {
	Addr        string
	Certificate []byte // in PEM

	mu   sync.Mutex
	sent []RelayedMail
	// attempts counts messages, including those that were refused.
	attempts int
	refusal  *smtp.SMTPError
	lose     int           // how many answers to lose
	held     chan struct{} // not nil while answers are held back
	release  chan struct{}
}

// RelayedMail is a message that would have been sent.
type RelayedMail struct {
	From string
	To   []string
	Data string
}

// NewRelay starts a relay that runs until the test ends. Without STARTTLS, it is one
// that must not be used.
func NewRelay(t *testing.T, startTLS bool) *Relay {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "relay"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		DNSNames: []string{"localhost", RelayHost},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	r := &Relay{
		Certificate: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		release:     make(chan struct{}),
	}
	srv := smtp.NewServer(smtp.BackendFunc(func(c *smtp.Conn) (smtp.Session, error) { return &relaySession{relay: r, conn: c}, nil }))
	srv.Domain = "relay"
	if startTLS {
		srv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	} else {
		srv.AllowInsecureAuth = true
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(l.Addr().String())
	r.Addr = "localhost:" + port
	go srv.Serve(l)
	t.Cleanup(func() {
		r.Refuse(nil)
		srv.Close()
	})
	return r
}

// TLS returns settings that trust the relay.
func (r *Relay) TLS() *tls.Config {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(r.Certificate)
	return &tls.Config{RootCAs: pool}
}

// Refuse makes the relay refuse all messages, or accept and answer them again if
// refusal is nil.
func (r *Relay) Refuse(refusal *smtp.SMTPError) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refusal, r.attempts = refusal, 0
	if r.held != nil {
		close(r.release)
		r.held, r.release = nil, make(chan struct{})
	}
}

// LoseAnswers breaks the next connections after the message has been sent.
func (r *Relay) LoseAnswers(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lose = n
}

// HoldAnswers sends the next messages without answering, and reports each on the
// channel. Refuse ends that.
func (r *Relay) HoldAnswers() (accepted <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held = make(chan struct{}, 100)
	return r.held
}

// Sent returns what has been sent, and how many attempts there were since the last
// call of Refuse.
func (r *Relay) Sent() ([]RelayedMail, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.sent), r.attempts
}

type relaySession struct {
	relay    *Relay
	conn     *smtp.Conn
	signedIn bool
	mail     RelayedMail
}

func (s *relaySession) AuthMechanisms() []string { return []string{sasl.Plain, sasl.Login} }

func (s *relaySession) Auth(string) (sasl.Server, error) {
	return sasl.NewPlainServer(func(_, username, password string) error {
		if username != RelayUsername || password != RelayPassword {
			return &smtp.SMTPError{Code: 535, EnhancedCode: smtp.NoEnhancedCode, Message: "Authentication Credentials Invalid"}
		}
		s.signedIn = true
		return nil
	}), nil
}

func (s *relaySession) Reset()        { s.mail = RelayedMail{} }
func (s *relaySession) Logout() error { return nil }

func (s *relaySession) Mail(from string, _ *smtp.MailOptions) error {
	if !s.signedIn {
		return &smtp.SMTPError{Code: 530, EnhancedCode: smtp.NoEnhancedCode, Message: "Authentication required"}
	}
	s.mail.From = from
	return nil
}

func (s *relaySession) Rcpt(to string, _ *smtp.RcptOptions) error {
	if to == "unknown@example.org" {
		return &smtp.SMTPError{Code: 553, EnhancedCode: smtp.NoEnhancedCode, Message: "<" + to + "> address unknown"}
	}
	s.mail.To = append(s.mail.To, to)
	return nil
}

func (s *relaySession) Data(body io.Reader) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	s.mail.Data = string(data)
	r := s.relay
	r.mu.Lock()
	r.attempts++
	if r.refusal != nil {
		defer r.mu.Unlock()
		return r.refusal
	}
	id := len(r.sent)
	r.sent = append(r.sent, s.mail)
	lose, held, release := r.lose > 0, r.held, r.release
	if lose {
		r.lose--
	}
	r.mu.Unlock()
	if held != nil {
		held <- struct{}{}
		<-release
	}
	if lose {
		s.conn.Conn().Close()
	}
	return &smtp.SMTPError{Code: 250, EnhancedCode: smtp.NoEnhancedCode, Message: fmt.Sprintf("Ok 0102-%d-000000", id)}
}
