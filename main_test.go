package main

import (
	"io"
	"net"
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
	if cfg.IMAPProxy != "none" {
		t.Errorf("a proxy is assumed by default: %q", cfg.IMAPProxy)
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

func TestListenIMAP(t *testing.T) {
	for _, tt := range []struct {
		addr, proxy string
		ok          bool
	}{
		{"127.0.0.1:0", "none", true},
		{"localhost:0", "none", true},
		{":0", "none", false},
		{"0.0.0.0:0", "none", false},
		{":0", "plain", true},
		{":0", "proxy-protocol", true},
	} {
		l, err := listenIMAP(tt.addr, tt.proxy)
		if err == nil {
			l.Close()
		}
		if (err == nil) != tt.ok {
			t.Errorf("%s with proxy %s: %v", tt.addr, tt.proxy, err)
		}
	}
}

func TestProxyProtocol(t *testing.T) {
	l, err := listenIMAP("127.0.0.1:0", "proxy-protocol")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	accept := func(sent string) net.Conn {
		client, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { client.Close() })
		if _, err := io.WriteString(client, sent); err != nil {
			t.Fatal(err)
		}
		conn, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}

	conn := accept("PROXY TCP4 203.0.113.7 192.0.2.1 5555 993\r\n")
	// The IMAP server relies on this type to limit wrong passwords.
	if addr, ok := conn.RemoteAddr().(*net.TCPAddr); !ok || addr.IP.String() != "203.0.113.7" {
		t.Errorf("remote address = %v", conn.RemoteAddr())
	}
	if _, err := accept("a LOGIN alice@example.com secret\r\n").Read(make([]byte, 1)); err == nil {
		t.Error("a connection without the header was accepted")
	}
}
