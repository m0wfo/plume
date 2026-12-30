// Package auth checks the app passwords that people use in their mail apps.
// The identity provider issues them, and plume asks it about each one with
// token introspection (RFC 7662). It never logs or stores them.
package auth

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	// answerTTL is how long an answer counts before plume asks again, so it is
	// also about how long a deleted app password keeps working.
	answerTTL = 5 * time.Minute
	// graceTTL is how long an app password keeps working after it was last
	// confirmed, while the identity provider can't answer.
	graceTTL = time.Hour
	// graceRetry is how often to ask again during that time.
	graceRetry = time.Minute

	// Each network address may try this many different wrong passwords in each
	// window.
	maxGuesses  = 20
	guessWindow = 5 * time.Minute

	sweepInterval = time.Minute
)

var (
	// ErrRefused means that the address or the app password is wrong.
	ErrRefused = errors.New("wrong address or app password")
	// ErrUnavailable means that the app password can't be checked now, and says
	// nothing about whether it is right.
	ErrUnavailable = errors.New("can't check app passwords now")
)

// Config says which identity provider to ask, and who plume is to it.
type Config struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	Addresses    []string // the mailboxes that people can sign in to
}

// Checker checks app passwords. It is safe for concurrent use.
type Checker struct {
	issuer       string
	clientID     string
	clientSecret string
	http         *http.Client
	log          *slog.Logger

	asking singleflight.Group // by token hash

	mu       sync.Mutex
	endpoint string // for introspection, empty until discovered
	// owners has the subject that each lower-case address belongs to, or "" if
	// nobody has signed in to it yet. It lasts as long as the mail does: until
	// plume stops.
	owners    map[string]string
	answers   map[tokenHash]answer
	guesses   map[netip.Prefix]guessCount
	nextSweep time.Time
}

type tokenHash [sha256.Size]byte

// answer is what the identity provider last said about a token.
type answer struct {
	refusal string // why the token doesn't work, or empty if it does
	subject string
	email   string // lower-case, and empty unless verified
	expires time.Time

	askAgain time.Time
	forget   time.Time
}

type guessCount struct {
	n     int
	reset time.Time
}

// New creates a Checker. It does not contact the identity provider yet, so
// plume can start and receive mail while that is down.
func New(cfg Config, log *slog.Logger) (*Checker, error) {
	issuer := strings.TrimSuffix(cfg.Issuer, "/")
	if err := checkURL(issuer); err != nil {
		return nil, fmt.Errorf("issuer: %w", err)
	}
	if cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("the client ID and secret for the identity provider are required")
	}
	c := &Checker{
		issuer:       issuer,
		clientID:     cfg.ClientID,
		clientSecret: cfg.ClientSecret,
		http: &http.Client{
			Timeout: 10 * time.Second,
			// A redirect could send the token somewhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		log:     log,
		owners:  make(map[string]string),
		answers: make(map[tokenHash]answer),
		guesses: make(map[netip.Prefix]guessCount),
	}
	for _, address := range cfg.Addresses {
		c.owners[strings.ToLower(address)] = ""
	}
	return c, nil
}

// checkURL refuses URLs that would send secrets over the network in the clear.
func checkURL(s string) error {
	u, err := url.Parse(s)
	if err != nil {
		return err
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	local := u.Hostname() == "localhost" || ip.IsLoopback()
	if u.Host == "" || (u.Scheme != "https" && !(u.Scheme == "http" && local)) {
		return fmt.Errorf("%q is not an https URL", s)
	}
	return nil
}

// Check reports whether the password lets someone at a network address sign in
// to the mailbox. If it does, a connection that stays open must be checked again
// at the returned time. Otherwise the error is ErrRefused or ErrUnavailable.
func (c *Checker) Check(address, password string, from netip.Addr) (again time.Time, err error) {
	address = strings.ToLower(address)
	c.mu.Lock()
	_, known := c.owners[address]
	c.mu.Unlock()
	if !known || password == "" {
		// Leave the address out, in case someone swapped it with the password.
		c.log.Info("sign-in refused", "from", from, "reason", "no such mailbox, or no password")
		return time.Time{}, ErrRefused
	}

	hash := tokenHash(sha256.Sum256([]byte(password)))
	// Mail apps open several connections at once. One question is enough.
	v, err, _ := c.asking.Do(string(hash[:]), func() (any, error) { return c.lookUp(hash, password, from) })
	if err != nil {
		return time.Time{}, err
	}
	ans := v.(answer)
	refusal := ans.refusal
	if refusal == "" {
		refusal = c.claim(address, ans)
	}
	if refusal != "" {
		c.log.Info("sign-in refused", "address", address, "from", from, "reason", refusal)
		return time.Time{}, ErrRefused
	}
	return ans.askAgain, nil
}

// claim checks that the token's subject owns the address, and returns why not.
// The first person to sign in with that address as their verified email becomes
// its owner. From then on only the subject counts, because a deleted user's email
// can be given to someone else.
func (c *Checker) claim(address string, ans answer) (refusal string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch owner := c.owners[address]; {
	case owner == ans.subject:
		return ""
	case owner != "" || ans.email != address:
		return "the app password belongs to someone else"
	}
	for other, owner := range c.owners {
		if owner == ans.subject {
			return "this person already has the mailbox " + other
		}
	}
	c.owners[address] = ans.subject
	return ""
}

// lookUp returns the remembered answer about a token, or asks for a new one.
func (c *Checker) lookUp(hash tokenHash, token string, from netip.Addr) (answer, error) {
	c.mu.Lock()
	now := time.Now()
	c.sweep(now)
	old, ok := c.answers[hash]
	if ok && now.Before(old.askAgain) {
		c.mu.Unlock()
		return old, nil
	}
	// Tokens that worked a moment ago aren't guesses.
	confirmed := ok && old.refusal == ""
	if !confirmed && !c.countGuess(from, now) {
		c.mu.Unlock()
		c.log.Warn("too many wrong app passwords", "from", from)
		return answer{}, ErrUnavailable
	}
	c.mu.Unlock()

	ans, err := c.introspect(token)

	c.mu.Lock()
	defer c.mu.Unlock()
	now = time.Now()
	if !confirmed && (err != nil || ans.refusal == "") {
		c.uncountGuess(from)
	}
	if err != nil {
		c.log.Error("can't check an app password with the identity provider", "err", err)
		if !confirmed || !now.Before(old.forget) {
			return answer{}, ErrUnavailable
		}
		old.askAgain = earliest(now.Add(graceRetry), old.forget)
		c.answers[hash] = old
		return old, nil
	}

	ans.askAgain = now.Add(answerTTL)
	ans.forget = ans.askAgain
	if ans.refusal == "" {
		ans.askAgain = earliest(ans.askAgain, ans.expires)
		ans.forget = earliest(now.Add(graceTTL), ans.expires)
	}
	c.answers[hash] = ans
	return ans, nil
}

// earliest returns the earlier time. A zero limit means that there is none.
func earliest(t, limit time.Time) time.Time {
	if !limit.IsZero() && limit.Before(t) {
		return limit
	}
	return t
}

// countGuess counts an attempt against a network address, and reports whether it
// is allowed. c.mu must be held.
func (c *Checker) countGuess(from netip.Addr, now time.Time) bool {
	network := networkOf(from)
	count := c.guesses[network]
	if !now.Before(count.reset) {
		count = guessCount{reset: now.Add(guessWindow)}
	}
	if count.n >= maxGuesses {
		return false
	}
	count.n++
	c.guesses[network] = count
	return true
}

// uncountGuess takes back an attempt that was not a wrong password. c.mu must be
// held.
func (c *Checker) uncountGuess(from netip.Addr) {
	network := networkOf(from)
	if count := c.guesses[network]; count.n > 0 {
		count.n--
		c.guesses[network] = count
	}
}

// networkOf returns what one user controls: an IPv4 address or an IPv6 /64.
func networkOf(addr netip.Addr) netip.Prefix {
	addr = addr.Unmap()
	bits := 64
	if addr.Is4() {
		bits = 32
	}
	network, _ := addr.WithZone("").Prefix(bits)
	return network
}

// sweep drops what is out of date. c.mu must be held.
func (c *Checker) sweep(now time.Time) {
	if now.Before(c.nextSweep) {
		return
	}
	c.nextSweep = now.Add(sweepInterval)
	for hash, ans := range c.answers {
		if !now.Before(ans.forget) {
			delete(c.answers, hash)
		}
	}
	for network, count := range c.guesses {
		if !now.Before(count.reset) {
			delete(c.guesses, network)
		}
	}
}
