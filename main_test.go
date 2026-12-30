package main

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
)

func TestConfig(t *testing.T) {
	t.Setenv("PLUME_MAILBOXES", "a@example.com,b@example.com")
	t.Setenv("PLUME_SMTP_ADDR", ":25")
	t.Setenv("PLUME_IMAP_ADDR", ":143")

	var cfg config
	parser, err := kong.New(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parser.Parse([]string{"--imap-addr=:1143", "--oidc-issuer=https://id.example.com", "--oidc-client-id=plume"}); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Mailbox) != 2 {
		t.Errorf("mailboxes = %q", cfg.Mailbox)
	}
	if cfg.SMTPAddr != ":25" {
		t.Errorf("the environment did not replace the default: %q", cfg.SMTPAddr)
	}
	if cfg.IMAPAddr != ":1143" {
		t.Errorf("the flag did not win over the environment: %q", cfg.IMAPAddr)
	}
}

func TestParseMailboxes(t *testing.T) {
	got, err := parseMailboxes([]string{" Alice@Example.com", "bob@example.com"})
	if want := []string{"alice@example.com", "bob@example.com"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("got %v, %v", got, err)
	}
	for _, bad := range [][]string{{"alice"}, {""}, {"a@b", "A@b"}, {"alice@example.com:hunter2"}} {
		if _, err := parseMailboxes(bad); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestRefusesIMAPOnTheNetwork(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // so that it stops at once if it does start
	cfg := config{
		Mailbox: []string{"alice@example.com"}, SMTPAddr: "127.0.0.1:0",
		OIDCIssuer: "https://id.example.com", OIDCClientID: "plume", ClientSecret: "x",
	}
	for addr, ok := range map[string]bool{"127.0.0.1:0": true, "localhost:0": true, ":0": false, "0.0.0.0:0": false} {
		cfg.IMAPAddr = addr
		if err := run(ctx, cfg, slog.New(slog.DiscardHandler)); (err == nil) != ok {
			t.Errorf("%s: %v", addr, err)
		}
	}
}
