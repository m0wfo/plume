package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/m0wfo/plume/internal/store"
	"github.com/m0wfo/plume/internal/store/memory"
)

const (
	issuer = "https://id.example.com"
	alice  = "alice@example.com"
	bob    = "bob@example.com"
	secret = "s3cret:+ %"
)

var home = netip.MustParseAddr("192.0.2.1")

// provider is an identity provider that answers without a network, so that tests
// can run on a fake clock.
type provider struct {
	mu     sync.Mutex
	tokens map[string]map[string]any
	down   bool
	asked  int
}

func (p *provider) RoundTrip(req *http.Request) (*http.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	time.Sleep(time.Millisecond) // so that simultaneous questions overlap
	if p.down {
		return nil, errors.New("connection refused")
	}
	w := httptest.NewRecorder()
	switch req.Method + " " + req.URL.String() {
	case "GET " + issuer + "/.well-known/openid-configuration":
		json.NewEncoder(w).Encode(map[string]any{"issuer": issuer, "introspection_endpoint": issuer + "/introspect"})
	case "POST " + issuer + "/introspect":
		id, password, _ := req.BasicAuth()
		if id != "plume" || password != url.QueryEscape(secret) {
			w.WriteHeader(http.StatusUnauthorized)
			break
		}
		p.asked++
		body, _ := io.ReadAll(req.Body)
		form, _ := url.ParseQuery(string(body))
		if claims, ok := p.tokens[form.Get("token")]; ok {
			json.NewEncoder(w).Encode(claims)
		} else {
			io.WriteString(w, `{"active":false}`)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
	return w.Result(), nil
}

func (p *provider) set(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

func (p *provider) wantAsked(t *testing.T, want int) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.asked != want {
		t.Errorf("asked %d times, want %d", p.asked, want)
	}
}

// claims describes a working app password, with changes given as key and value.
func claims(sub, email string, changes ...any) map[string]any {
	c := map[string]any{
		"active": true, "iss": issuer, "aud": "plume", "sub": sub, "scope": "other " + mailScope,
		"email": email, "email_verified": true,
	}
	for i := 0; i < len(changes); i += 2 {
		c[changes[i].(string)] = changes[i+1]
	}
	return c
}

func setup(t *testing.T) (*Checker, *provider) {
	t.Helper()
	p := &provider{tokens: map[string]map[string]any{
		"alice-1": claims("a", "Alice@Example.com"),
		"alice-2": claims("a", alice),
		"bob-1":   claims("b", bob),
	}}
	st := store.New(memory.New(), 1<<20)
	for _, address := range []string{alice, bob} {
		if _, err := st.AddAccount(t.Context(), address, store.Login{}); err != nil {
			t.Fatal(err)
		}
	}
	c, err := New(Config{Issuer: issuer + "/", ClientID: "plume", ClientSecret: secret}, st, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	c.http.Transport = p
	return c, p
}

func check(t *testing.T, c *Checker, address, password string, want error) time.Time {
	t.Helper()
	_, again, err := c.Check(t.Context(), address, password, home)
	if !errors.Is(err, want) {
		t.Errorf("%s with %s: got %v, want %v", address, password, err, want)
	}
	return again
}

func TestRefusals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := setup(t)
		for name, claims := range map[string]map[string]any{
			"inactive":    claims("a", alice, "active", false),
			"no scope":    claims("a", alice, "scope", "openid "+mailScope+"x"),
			"issuer":      claims("a", alice, "iss", "https://evil.example"),
			"audience":    claims("a", alice, "aud", "other"),
			"no subject":  claims("", alice),
			"unverified":  claims("a", alice, "email_verified", false),
			"no email":    claims("a", ""),
			"other email": claims("a", bob),
			"expired":     claims("a", alice, "exp", time.Now().Unix()),
		} {
			p.tokens = map[string]map[string]any{name: claims}
			check(t, c, alice, name, ErrRefused)
		}
		check(t, c, alice, "", ErrRefused)
		check(t, c, alice, "unknown", ErrRefused)
		check(t, c, "carol@example.com", "alice-1", ErrRefused)
	})
}

func TestMailboxBelongsToFirstSubject(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := setup(t)
		check(t, c, "ALICE@example.com", "alice-1", nil)
		check(t, c, alice, "alice-2", nil)
		check(t, c, alice, "bob-1", ErrRefused)
		check(t, c, bob, "alice-1", ErrRefused)

		p.tokens["new-user"] = claims("c", alice)
		p.tokens["renamed"] = claims("a", bob)
		check(t, c, alice, "new-user", ErrRefused)
		check(t, c, alice, "renamed", nil)
		check(t, c, bob, "renamed", ErrRefused)
		check(t, c, bob, "bob-1", nil)
	})
}

func TestAnswersAreRemembered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := setup(t)
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() { check(t, c, alice, "alice-1", nil) })
		}
		wg.Wait()
		check(t, c, alice, "wrong", ErrRefused)
		check(t, c, alice, "wrong", ErrRefused)
		p.wantAsked(t, 2)

		p.set(func() { delete(p.tokens, "alice-1") })
		again := check(t, c, alice, "alice-1", nil)
		time.Sleep(time.Until(again) - 1)
		check(t, c, alice, "alice-1", nil)
		time.Sleep(1)
		check(t, c, alice, "alice-1", ErrRefused)
	})
}

func TestExpiryEndsSooner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := setup(t)
		exp := time.Now().Add(time.Minute).Truncate(time.Second)
		p.tokens["short"] = claims("a", alice, "exp", exp.Unix())
		if again := check(t, c, alice, "short", nil); !again.Equal(exp) {
			t.Errorf("check again at %v, want %v", again, exp)
		}
		time.Sleep(time.Until(exp))
		p.set(func() { p.down = true })
		check(t, c, alice, "short", ErrUnavailable)
		p.set(func() { p.down = false })
		check(t, c, alice, "short", ErrRefused)
	})
}

func TestProviderDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := setup(t)
		p.down = true
		for range 2 * maxGuesses { // an outage must not use up anyone's attempts
			check(t, c, alice, "alice-1", ErrUnavailable)
		}
		p.set(func() { p.down = false })
		confirmed := time.Now()
		again := check(t, c, alice, "alice-1", nil)
		p.set(func() { p.down = true })
		for time.Since(confirmed) < graceTTL-time.Second {
			time.Sleep(time.Until(again))
			if time.Since(confirmed) >= graceTTL {
				break
			}
			again = check(t, c, alice, "alice-1", nil)
		}
		time.Sleep(time.Until(confirmed.Add(graceTTL + time.Second)))
		check(t, c, alice, "alice-1", ErrUnavailable)
		p.set(func() { p.down = false })
		check(t, c, alice, "alice-1", nil)

		c, _ = setup(t)
		c.clientSecret = "old"
		check(t, c, alice, "alice-1", ErrUnavailable)
	})
}

func TestGuessesAreLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, p := setup(t)
		check(t, c, alice, "alice-1", nil)
		for i := range maxGuesses {
			check(t, c, alice, fmt.Sprint("guess ", i), ErrRefused)
		}
		check(t, c, alice, "one more", ErrUnavailable)
		p.wantAsked(t, 1+maxGuesses)

		// Someone else, and an app that is already in, are not affected.
		if _, _, err := c.Check(t.Context(), bob, "bob-1", netip.MustParseAddr("192.0.2.2")); err != nil {
			t.Error(err)
		}
		time.Sleep(answerTTL - time.Second)
		check(t, c, alice, "alice-1", nil)
		time.Sleep(time.Second)
		check(t, c, alice, "one more", ErrRefused)

		time.Sleep(2 * graceTTL)
		check(t, c, alice, "alice-1", nil)
		if len(c.answers) != 1 || len(c.guesses) != 1 {
			t.Errorf("%d answers and %d networks were kept", len(c.answers), len(c.guesses))
		}
	})
}

func TestNetworkOf(t *testing.T) {
	for in, want := range map[string]string{
		"::ffff:192.0.2.1": "192.0.2.1/32",
		"2001:db8::1":      "2001:db8::/64",
		"fe80::1%eth0":     "fe80::/64",
	} {
		if got := networkOf(netip.MustParseAddr(in)).String(); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}

func TestSecretsStayOffTheNetworkAndLogs(t *testing.T) {
	for _, bad := range []string{"", "id.example.com", "http://id.example.com", "http://localhost.example.com"} {
		if _, err := New(Config{Issuer: bad, ClientID: "plume", ClientSecret: secret}, nil, slog.Default()); err == nil {
			t.Errorf("issuer %q was accepted", bad)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		c, p := setup(t)
		var log strings.Builder
		c.log = slog.New(slog.NewTextHandler(&log, nil))
		check(t, c, alice, "alice-1", nil)
		check(t, c, bob, "alice-1", ErrRefused)
		check(t, c, "alice-1", alice, ErrRefused) // the wrong way round
		p.set(func() { p.down = true })
		check(t, c, bob, "bob-1", ErrUnavailable)
		if out := log.String(); out == "" || strings.Contains(out, "alice-1") || strings.Contains(out, "bob-1") || strings.Contains(out, "s3cret") {
			t.Errorf("log: %s", out)
		}
	})
}

func TestTokenWithoutAddress(t *testing.T) {
	c, p := setup(t)
	p.set(func() {
		p.tokens["unverified"] = claims("x", bob, "email_verified", false)
		p.tokens["stranger"] = claims("y", "carol@example.com")
		p.tokens["renamed"] = claims("a", "new@example.com")
	})
	id, email, _, err := c.CheckToken(t.Context(), "alice-1", home)
	if err != nil || email != alice {
		t.Fatalf("got %q, %v", email, err)
	}
	if same, _, err := c.Check(t.Context(), alice, "alice-2", home); err != nil || same != id {
		t.Errorf("the password leads to %q, %v, and the token to %q", same, err, id)
	}
	// The account belongs to the person now, whatever their email is.
	if same, _, _, err := c.CheckToken(t.Context(), "renamed", home); err != nil || same != id {
		t.Errorf("got %q, %v, want %q", same, err, id)
	}
	for _, token := range []string{"", "wrong", "unverified", "stranger"} {
		if _, _, _, err := c.CheckToken(t.Context(), token, home); !errors.Is(err, ErrRefused) {
			t.Errorf("%q: %v", token, err)
		}
	}
}
