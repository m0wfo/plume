package main

import (
	"maps"
	"testing"

	"github.com/alecthomas/kong"
)

func TestConfig(t *testing.T) {
	t.Setenv("PLUME_MAILBOXES", "a@example.com:one,b@example.com:two")
	t.Setenv("PLUME_SMTP_ADDR", ":25")
	t.Setenv("PLUME_IMAP_ADDR", ":143")

	var cfg config
	parser, err := kong.New(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parser.Parse([]string{"--imap-addr=:1143"}); err != nil {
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
	got, err := parseMailboxes([]string{"Alice@Example.com:se:cret"})
	if want := map[string]string{"alice@example.com": "se:cret"}; err != nil || !maps.Equal(got, want) {
		t.Errorf("got %v, %v", got, err)
	}
	for _, bad := range [][]string{{"alice@example.com"}, {"alice@example.com:"}, {"alice:x"}, {"a@b:x", "A@b:y"}} {
		if _, err := parseMailboxes(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
