package main

import (
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/alecthomas/kong"

	"github.com/m0wfo/plume/internal/smtpd"
)

func TestConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plume.yaml")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLUME_CONFIG", path)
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
	if cfg.Config != path {
		t.Errorf("config = %q", cfg.Config)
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

// A wrong certificate must stop plume at the start, not when mail arrives.
func TestWrongCertificate(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, files := range [][2]string{{empty, ""}, {"", empty}, {empty, empty}, {filepath.Join(dir, "missing.pem"), empty}} {
		if _, err := smtpd.TLSConfig(files[0], files[1], "mx.example.com", slog.New(slog.DiscardHandler)); err == nil {
			t.Errorf("%q was accepted", files)
		}
	}
}

func TestListenBehindProxy(t *testing.T) {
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
		{":0", "x-forwarded-for", true},
	} {
		l, err := listenBehindProxy(tt.addr, tt.proxy, "--imap-proxy")
		if err == nil {
			l.Close()
		}
		if (err == nil) != tt.ok {
			t.Errorf("%s with proxy %s: %v", tt.addr, tt.proxy, err)
		}
	}
}

func TestProxyProtocol(t *testing.T) {
	l, err := listenBehindProxy("127.0.0.1:0", "proxy-protocol", "--imap-proxy")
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
