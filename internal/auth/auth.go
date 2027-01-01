// Package auth checks the app passwords that people use in their mail apps.
// The identity provider issues them, and plume asks it about each one with
// token introspection (RFC 7662). It never logs or stores them.
package auth

import (
	"context"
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

	"github.com/m0wfo/plume/internal/store"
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
}

// Accounts knows who owns each account, as store.Store does.
type Accounts interface {
	ByAddress(ctx context.Context, address string) (store.AccountID, error)
	SignIn(ctx context.Context, address string, login store.Login, verifiedEmail string) (store.AccountID, error)
	SignInLogin(ctx context.Context, login store.Login, verifiedEmail string) (store.AccountID, error)
}

// Checker checks app passwords. It is safe for concurrent use.
type Checker struct {
	issuer       string
	clientID     string
	clientSecret string
	accounts     Accounts
	http         *http.Client
	log          *slog.Logger

	asking singleflight.Group // by token hash

	mu        sync.Mutex
	endpoint  string // for introspection, empty until discovered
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
func New(cfg Config, accounts Accounts, log *slog.Logger) (*Checker, error) {
	issuer := strings.TrimSuffix(cfg.Issuer, "/")
	if err := checkURL(issuer); err != nil {
		return nil, fmt.Errorf("issuer: %w", err)
	}
	if cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("the client ID and secret for the identity provider are required")
	}
	return &Checker{
		issuer:       issuer,
		clientID:     cfg.ClientID,
		clientSecret: cfg.ClientSecret,
		accounts:     accounts,
		http: &http.Client{
			Timeout: 10 * time.Second,
			// A redirect could send the token somewhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		log:     log,
		answers: make(map[tokenHash]answer),
		guesses: make(map[netip.Prefix]guessCount),
	}, nil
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

// Check returns the account with an address if the password lets someone at a
// network address sign in to it. A connection that stays open must be checked
// again at the returned time. The error is ErrRefused or ErrUnavailable.
func (c *Checker) Check(ctx context.Context, address, password string, from netip.Addr) (id store.AccountID, again time.Time, err error) {
	// Don't ask the identity provider if the answer can't matter.
	_, err = c.accounts.ByAddress(ctx, address)
	if errors.Is(err, store.ErrNoAccount) || errors.Is(err, store.ErrDisabled) || password == "" {
		// Leave the address out, in case someone swapped it with the password.
		c.log.Info("sign-in refused", "from", from, "reason", "no such account, a disabled one, or no password")
		return "", time.Time{}, ErrRefused
	} else if err != nil {
		c.log.Error("can't look up an account", "err", err)
		return "", time.Time{}, ErrUnavailable
	}

	id, _, again, err = c.signIn(ctx, address, password, from)
	return id, again, err
}

// CheckToken does the same for a token that came without an address. It also
// returns the email address of the person, if the identity provider has verified
// it.
func (c *Checker) CheckToken(ctx context.Context, token string, from netip.Addr) (id store.AccountID, email string, again time.Time, err error) {
	if token == "" {
		return "", "", time.Time{}, ErrRefused
	}
	return c.signIn(ctx, "", token, from)
}

// signIn checks a token and finds the account of its owner, which must have the
// address if there is one.
func (c *Checker) signIn(ctx context.Context, address, token string, from netip.Addr) (id store.AccountID, email string, again time.Time, err error) {
	hash := tokenHash(sha256.Sum256([]byte(token)))
	// Mail apps open several connections at once. One question is enough.
	v, err, _ := c.asking.Do(string(hash[:]), func() (any, error) { return c.lookUp(hash, token, from) })
	if err != nil {
		return "", "", time.Time{}, err
	}
	ans := v.(answer)
	refusal := ans.refusal
	if refusal == "" {
		login := store.Login{Issuer: c.issuer, Subject: ans.subject}
		if address == "" {
			id, err = c.accounts.SignInLogin(ctx, login, ans.email)
		} else {
			id, err = c.accounts.SignIn(ctx, address, login, ans.email)
		}
		switch {
		case err == nil:
			return id, ans.email, ans.askAgain, nil
		case errors.Is(err, store.ErrNoAccount), errors.Is(err, store.ErrNotOwner):
			refusal = "the token belongs to someone else, or to nobody here"
		case errors.Is(err, store.ErrDisabled):
			refusal = "the account is disabled"
		case errors.Is(err, store.ErrConflict):
			refusal = "this person already has another account, or someone else has just signed in to this one"
		default:
			c.log.Error("can't look up an account", "err", err)
			return "", "", time.Time{}, ErrUnavailable
		}
	}
	c.log.Info("sign-in refused", "address", address, "from", from, "reason", refusal)
	return "", "", time.Time{}, ErrRefused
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
