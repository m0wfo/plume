package main

import "testing"

func TestParseConfig(t *testing.T) {
	const oidc = "oidc: {issuer: https://id.example.com/, client_id: plume}\n"
	cfg, err := parseConfig([]byte(oidc + `
users:
  - email: Alice@Example.com
  - email: bob@example.com
    sub: 0b9c6d1e
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Users) != 2 || cfg.Users[0] != (user{Email: "alice@example.com"}) || cfg.Users[1] != (user{"bob@example.com", "0b9c6d1e"}) {
		t.Errorf("users = %v", cfg.Users)
	}
	if cfg.OIDC.Issuer != "https://id.example.com" || cfg.OIDC.ClientID != "plume" {
		t.Errorf("oidc = %v", cfg.OIDC)
	}

	for name, bad := range map[string]string{
		"empty":         "",
		"no users":      oidc,
		"no issuer":     "oidc: {client_id: plume}\nusers: [{email: a@b}]",
		"no client":     "oidc: {issuer: https://id.example.com}\nusers: [{email: a@b}]",
		"unknown field": oidc + "users: [{email: a@b, password: x}]",
		"no address":    oidc + "users: [{sub: x}]",
		"bad address":   oidc + "users: [{email: a}]",
		"display name":  oidc + "users: [{email: 'A <a@b>'}]",
		"same address":  oidc + "users: [{email: a@b}, {email: A@b}]",
		"same sub":      oidc + "users: [{email: a@b, sub: x}, {email: c@d, sub: x}]",
		"not YAML":      oidc + "users: [",
		"two documents": oidc + "users: [{email: a@b}]\n---\nusers: [{email: c@d}]",
	} {
		if _, err := parseConfig([]byte(bad)); err == nil {
			t.Errorf("%s: no error", name)
		} else {
			t.Logf("%s: %v", name, err)
		}
	}
}
