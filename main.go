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
	"syscall"
	"time"

	"github.com/alecthomas/kong"
	"github.com/pires/go-proxyproto"

	"github.com/m0wfo/plume/internal/auth"
	"github.com/m0wfo/plume/internal/imapd"
	"github.com/m0wfo/plume/internal/smtpd"
	"github.com/m0wfo/plume/internal/store"
	"github.com/m0wfo/plume/internal/store/memory"
)

const clientSecretVariable = "PLUME_OIDC_CLIENT_SECRET"

type config struct {
	Config    string `required:"" type:"existingfile" env:"PLUME_CONFIG" placeholder:"FILE" help:"YAML file with the identity provider and the users."`
	SMTPAddr  string `name:"smtp-addr" env:"PLUME_SMTP_ADDR" default:"127.0.0.1:2525" help:"Address to receive mail on."`
	IMAPAddr  string `name:"imap-addr" env:"PLUME_IMAP_ADDR" default:"127.0.0.1:1143" help:"Address to serve IMAP on. It must be on this machine unless --imap-proxy is set."`
	IMAPProxy string `name:"imap-proxy" env:"PLUME_IMAP_PROXY" enum:"none,plain,proxy-protocol" default:"none" help:"What handles TLS in front of IMAP: none, plain (a proxy that keeps the client's address) or proxy-protocol (one that sends it in a PROXY header)."`
	Hostname  string `env:"PLUME_HOSTNAME" default:"localhost" help:"Name that the SMTP server gives for itself."`
	// ClientSecret is not a flag, because other users on the machine can see those.
	ClientSecret    string `kong:"-"`
	MaxMessageBytes int64  `env:"PLUME_MAX_MESSAGE_BYTES" default:"10485760" help:"Largest message to accept."`
	MaxMailboxBytes int64  `env:"PLUME_MAX_MAILBOX_BYTES" default:"67108864" help:"Most mail to keep for each user. Mail that does not fit is refused."`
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
	file, err := readConfig(cfg.Config)
	if err != nil {
		return err
	}
	if cfg.ClientSecret == "" {
		return fmt.Errorf("set %s to plume's client secret at the identity provider", clientSecretVariable)
	}
	st := store.New(memory.New(), cfg.MaxMailboxBytes)
	for _, u := range file.Users {
		var login store.Login
		if u.Sub != "" {
			login = store.Login{Issuer: file.OIDC.Issuer, Subject: u.Sub}
		}
		if _, err := st.AddAccount(ctx, u.Email, login); err != nil {
			return err
		}
	}
	checker, err := auth.New(auth.Config{
		Issuer:       file.OIDC.Issuer,
		ClientID:     file.OIDC.ClientID,
		ClientSecret: cfg.ClientSecret,
	}, st, log)
	if err != nil {
		return err
	}

	smtpListener, err := net.Listen("tcp", cfg.SMTPAddr)
	if err != nil {
		return err
	}
	defer smtpListener.Close()
	imapListener, err := listenIMAP(cfg.IMAPAddr, cfg.IMAPProxy)
	if err != nil {
		return err
	}
	defer imapListener.Close()

	smtpServer := smtpd.New(st, cfg.Hostname, cfg.MaxMessageBytes, log)
	imapServer := imapd.New(st, checker, log)

	failed := make(chan error, 2)
	go func() { failed <- smtpServer.Serve(smtpListener) }()
	go func() { failed <- imapServer.Serve(imapListener) }()
	log.Info("plume started", "smtp", smtpListener.Addr(), "imap", imapListener.Addr(), "users", len(file.Users))
	go cleanUp(ctx, st, log)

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

// listenIMAP listens where only this machine or a proxy that handles TLS can
// connect.
func listenIMAP(addr, proxy string) (net.Listener, error) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	switch proxy {
	case "plain":
	case "proxy-protocol":
		// Connections without the header are refused.
		return &proxyproto.Listener{Listener: l}, nil
	default:
		if tcp, ok := l.Addr().(*net.TCPAddr); !ok || !tcp.IP.IsLoopback() {
			l.Close()
			return nil, fmt.Errorf("refusing to serve IMAP on %s, because plume has no TLS and app passwords would cross the network in the clear: if a proxy handles TLS, set --imap-proxy", addr)
		}
	}
	return l, nil
}

// cleanUp deletes the remains of old mail every hour until ctx is done.
func cleanUp(ctx context.Context, st *store.Store, log *slog.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := st.CleanUp(ctx); err != nil {
				log.Error("can't clean up", "err", err)
			}
		case <-ctx.Done():
			return
		}
	}
}
