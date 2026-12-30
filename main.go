// Plume is a small mail server. It receives mail over SMTP, keeps it in memory
// and serves it over IMAP.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/alecthomas/kong"

	"github.com/m0wfo/plume/internal/auth"
	"github.com/m0wfo/plume/internal/imapd"
	"github.com/m0wfo/plume/internal/smtpd"
	"github.com/m0wfo/plume/internal/store"
)

const clientSecretVariable = "PLUME_OIDC_CLIENT_SECRET"

type config struct {
	Mailbox      []string `required:"" env:"PLUME_MAILBOXES" placeholder:"ADDRESS" help:"Mailbox to serve. Repeat the flag or separate with commas for more than one."`
	OIDCIssuer   string   `name:"oidc-issuer" required:"" env:"PLUME_OIDC_ISSUER" placeholder:"URL" help:"Identity provider that issues app passwords."`
	OIDCClientID string   `name:"oidc-client-id" required:"" env:"PLUME_OIDC_CLIENT_ID" placeholder:"ID" help:"Plume's client ID there. The secret comes only from $PLUME_OIDC_CLIENT_SECRET."`
	SMTPAddr     string   `name:"smtp-addr" env:"PLUME_SMTP_ADDR" default:"127.0.0.1:2525" help:"Address to receive mail on."`
	IMAPAddr     string   `name:"imap-addr" env:"PLUME_IMAP_ADDR" default:"127.0.0.1:1143" help:"Address to serve IMAP on. There is no TLS yet, so it must be on this machine."`
	Hostname     string   `env:"PLUME_HOSTNAME" default:"localhost" help:"Name that the SMTP server gives for itself."`
	// ClientSecret is not a flag, because other users on the machine can see those.
	ClientSecret    string `kong:"-"`
	MaxMessageBytes int64  `env:"PLUME_MAX_MESSAGE_BYTES" default:"10485760" help:"Largest message to accept."`
	MaxMailboxBytes int64  `env:"PLUME_MAX_MAILBOX_BYTES" default:"67108864" help:"Most mail to keep in memory for each mailbox. Mail that does not fit is refused."`
}

func main() {
	var cfg config
	kctx := kong.Parse(&cfg,
		kong.Name("plume"),
		kong.Description("Receives mail over SMTP, keeps it in memory and serves it over IMAP. Everything is lost when it stops."),
	)
	cfg.ClientSecret = os.Getenv(clientSecretVariable)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	kctx.FatalIfErrorf(run(ctx, cfg, slog.New(slog.NewTextHandler(os.Stderr, nil))))
}

// run serves until ctx is done or a server fails.
func run(ctx context.Context, cfg config, log *slog.Logger) error {
	addresses, err := parseMailboxes(cfg.Mailbox)
	if err != nil {
		return err
	}
	if cfg.ClientSecret == "" {
		return fmt.Errorf("set %s to plume's client secret at the identity provider", clientSecretVariable)
	}
	checker, err := auth.New(auth.Config{
		Issuer:       cfg.OIDCIssuer,
		ClientID:     cfg.OIDCClientID,
		ClientSecret: cfg.ClientSecret,
		Addresses:    addresses,
	}, log)
	if err != nil {
		return err
	}
	st := store.New(addresses, cfg.MaxMailboxBytes)

	smtpListener, err := net.Listen("tcp", cfg.SMTPAddr)
	if err != nil {
		return err
	}
	defer smtpListener.Close()
	imapListener, err := net.Listen("tcp", cfg.IMAPAddr)
	if err != nil {
		return err
	}
	defer imapListener.Close()
	if addr, ok := imapListener.Addr().(*net.TCPAddr); !ok || !addr.IP.IsLoopback() {
		return fmt.Errorf("refusing to serve IMAP on %s: there is no TLS yet, so app passwords would cross the network in the clear", cfg.IMAPAddr)
	}

	smtpServer := smtpd.New(st, cfg.Hostname, cfg.MaxMessageBytes, log)
	imapServer := imapd.New(st, checker, log)

	failed := make(chan error, 2)
	go func() { failed <- smtpServer.Serve(smtpListener) }()
	go func() { failed <- imapServer.Serve(imapListener) }()
	log.Info("plume started", "smtp", smtpListener.Addr(), "imap", imapListener.Addr(), "mailboxes", len(addresses))

	select {
	case err = <-failed:
	case <-ctx.Done():
		log.Info("shutting down")
	}

	// Let messages that are being received finish.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if shutdownErr := smtpServer.Shutdown(shutdownCtx); errors.Is(shutdownErr, context.DeadlineExceeded) {
		log.Warn("closed SMTP connections that were still open")
	}
	imapServer.Close()
	return err
}

// parseMailboxes returns the addresses in lower case.
func parseMailboxes(entries []string) ([]string, error) {
	var addresses []string
	for i, entry := range entries {
		address := strings.ToLower(strings.TrimSpace(entry))
		// Leave the entry out of errors, because it may hold a password.
		if strings.Contains(address, ":") {
			return nil, fmt.Errorf("mailbox %d has a password: give only the address, because the identity provider issues the passwords", i+1)
		}
		if !strings.Contains(address, "@") {
			return nil, fmt.Errorf("mailbox %d is not an email address", i+1)
		}
		if slices.Contains(addresses, address) {
			return nil, fmt.Errorf("mailbox %s is given twice", address)
		}
		addresses = append(addresses, address)
	}
	return addresses, nil
}
