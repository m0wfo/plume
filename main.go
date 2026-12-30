// Plume is a small mail server. It receives mail over SMTP, keeps it in memory
// and serves it over IMAP.
package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/alecthomas/kong"

	"github.com/m0wfo/plume/internal/imapd"
	"github.com/m0wfo/plume/internal/smtpd"
	"github.com/m0wfo/plume/internal/store"
)

type config struct {
	Mailbox         []string `required:"" env:"PLUME_MAILBOXES" placeholder:"ADDRESS:PASSWORD" help:"Mailbox to serve. Repeat the flag or separate with commas for more than one."`
	SMTPAddr        string   `name:"smtp-addr" env:"PLUME_SMTP_ADDR" default:"127.0.0.1:2525" help:"Address to receive mail on."`
	IMAPAddr        string   `name:"imap-addr" env:"PLUME_IMAP_ADDR" default:"127.0.0.1:1143" help:"Address to serve IMAP on. There is no TLS yet, so passwords cross the network in the clear."`
	Hostname        string   `env:"PLUME_HOSTNAME" default:"localhost" help:"Name that the SMTP server gives for itself."`
	MaxMessageBytes int64    `env:"PLUME_MAX_MESSAGE_BYTES" default:"10485760" help:"Largest message to accept."`
	MaxMailboxBytes int64    `env:"PLUME_MAX_MAILBOX_BYTES" default:"67108864" help:"Most mail to keep in memory for each mailbox. Mail that does not fit is refused."`
}

func main() {
	var cfg config
	kctx := kong.Parse(&cfg,
		kong.Name("plume"),
		kong.Description("Receives mail over SMTP, keeps it in memory and serves it over IMAP. Everything is lost when it stops."),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	kctx.FatalIfErrorf(run(ctx, cfg, slog.New(slog.NewTextHandler(os.Stderr, nil))))
}

// run serves until ctx is done or a server fails.
func run(ctx context.Context, cfg config, log *slog.Logger) error {
	passwords, err := parseMailboxes(cfg.Mailbox)
	if err != nil {
		return err
	}
	var addresses []string
	for address := range passwords {
		addresses = append(addresses, address)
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

	smtpServer := smtpd.New(st, cfg.Hostname, cfg.MaxMessageBytes, log)
	imapServer := imapd.New(st, func(address, password string) bool {
		want, ok := passwords[strings.ToLower(address)]
		return ok && subtle.ConstantTimeCompare([]byte(password), []byte(want)) == 1
	}, log)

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

// parseMailboxes turns "address:password" entries into passwords by lower-case
// address.
func parseMailboxes(entries []string) (map[string]string, error) {
	passwords := make(map[string]string)
	for i, entry := range entries {
		address, password, _ := strings.Cut(entry, ":")
		address = strings.ToLower(strings.TrimSpace(address))
		// Leave the entry out of errors, because it may hold a password.
		if !strings.Contains(address, "@") || password == "" {
			return nil, fmt.Errorf("mailbox %d is not in the form address:password", i+1)
		}
		if _, ok := passwords[address]; ok {
			return nil, fmt.Errorf("mailbox %s is given twice", address)
		}
		passwords[address] = password
	}
	return passwords, nil
}
