package auth

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// mailScope is what a token must allow: reading and sending mail.
const mailScope = "urn:ietf:params:oauth:scope:mail"

// introspect asks the identity provider about a token. An error means that it
// gave no usable answer, not that the token is wrong.
func (c *Checker) introspect(token string) (answer, error) {
	endpoint, err := c.discover()
	if err != nil {
		return answer{}, err
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(url.Values{"token": {token}}.Encode()))
	if err != nil {
		return answer{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// RFC 6749 section 2.3.1 wants both halves encoded.
	req.SetBasicAuth(url.QueryEscape(c.clientID), url.QueryEscape(c.clientSecret))

	var body struct {
		Active        bool   `json:"active"`
		Issuer        string `json:"iss"`
		Subject       string `json:"sub"`
		Audience      string `json:"aud"`
		Scope         string `json:"scope"`
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
		Expires       int64  `json:"exp"`
	}
	if err := c.do(req, &body); err != nil {
		return answer{}, err
	}

	ans := answer{subject: body.Subject}
	if body.EmailVerified {
		ans.email = strings.ToLower(body.Email)
	}
	if body.Expires != 0 {
		ans.expires = time.Unix(body.Expires, 0)
	}
	switch {
	case !body.Active:
		ans.refusal = "the app password is wrong, deleted or expired"
	case !slices.Contains(strings.Fields(body.Scope), mailScope):
		ans.refusal = "the token is not for mail"
	case body.Issuer != c.issuer || body.Audience != c.clientID || body.Subject == "":
		ans.refusal = "the token was issued by or for someone else"
	case !ans.expires.IsZero() && !time.Now().Before(ans.expires):
		ans.refusal = "the app password has expired"
	}
	return ans, nil
}

// discover returns the introspection endpoint. It asks the identity provider
// only until that has worked once.
func (c *Checker) discover() (string, error) {
	c.mu.Lock()
	endpoint := c.endpoint
	c.mu.Unlock()
	if endpoint != "" {
		return endpoint, nil
	}

	req, err := http.NewRequest(http.MethodGet, c.issuer+"/.well-known/openid-configuration", nil)
	if err != nil {
		return "", err
	}
	var body struct {
		Issuer   string `json:"issuer"`
		Endpoint string `json:"introspection_endpoint"`
	}
	if err := c.do(req, &body); err != nil {
		return "", err
	}
	if body.Issuer != c.issuer {
		return "", fmt.Errorf("%s says that its issuer is %q", req.URL, body.Issuer)
	}
	if err := checkURL(body.Endpoint); err != nil {
		return "", fmt.Errorf("introspection endpoint: %w", err)
	}
	c.mu.Lock()
	c.endpoint = body.Endpoint
	c.mu.Unlock()
	return body.Endpoint, nil
}

// do sends a request and decodes the JSON answer.
func (c *Checker) do(req *http.Request, into any) error {
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return fmt.Errorf("%s refused plume's client ID or secret", req.URL)
	default:
		return fmt.Errorf("%s answered %s", req.URL, resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(into); err != nil {
		return fmt.Errorf("%s: %w", req.URL, err)
	}
	return nil
}
