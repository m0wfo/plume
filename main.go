// Plume is a small mail server. It receives mail over SMTP, serves it over IMAP and
// JMAP, and sends it through an SMTP relay. It keeps mail in a database and an object
// store, or in memory.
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
	"github.com/emersion/go-smtp"
	"github.com/pires/go-proxyproto"

	"github.com/m0wfo/plume/internal/auth"
	"github.com/m0wfo/plume/internal/imapd"
	"github.com/m0wfo/plume/internal/jmapd"
	"github.com/m0wfo/plume/internal/outbound"
	"github.com/m0wfo/plume/internal/smtpd"
	"github.com/m0wfo/plume/internal/store"
	"github.com/m0wfo/plume/internal/store/memory"
	"github.com/m0wfo/plume/internal/store/mongodb"
	"github.com/m0wfo/plume/internal/store/s3"
)

const (
	clientSecretVariable  = "PLUME_OIDC_CLIENT_SECRET"
	databaseURIVariable   = "PLUME_DATABASE_URI"
	relayUserVariable     = "PLUME_RELAY_USERNAME"
	relayPasswordVariable = "PLUME_RELAY_PASSWORD"
)

type config struct {
	Config          string `required:"" type:"existingfile" env:"PLUME_CONFIG" placeholder:"FILE" help:"YAML file with the identity provider and the users."`
	SMTPAddr        string `name:"smtp-addr" env:"PLUME_SMTP_ADDR" default:"127.0.0.1:2525" help:"Address to receive mail on."`
	IMAPAddr        string `name:"imap-addr" env:"PLUME_IMAP_ADDR" default:"127.0.0.1:1143" help:"Address to serve IMAP on. It must be on this machine unless --imap-proxy is set."`
	IMAPProxy       string `name:"imap-proxy" env:"PLUME_IMAP_PROXY" enum:"none,plain,proxy-protocol" default:"none" help:"What handles TLS in front of IMAP: none, plain (a proxy that keeps the client's address) or proxy-protocol (one that sends it in a PROXY header)."`
	JMAPAddr        string `name:"jmap-addr" env:"PLUME_JMAP_ADDR" default:"127.0.0.1:8080" help:"Address to serve JMAP on. It must be on this machine unless --jmap-proxy is set."`
	JMAPProxy       string `name:"jmap-proxy" env:"PLUME_JMAP_PROXY" enum:"none,plain,proxy-protocol,x-forwarded-for" default:"none" help:"What handles TLS in front of JMAP: none, plain, proxy-protocol, or x-forwarded-for (a proxy that adds the client's address to that header)."`
	RelayAddr       string `name:"relay-addr" env:"PLUME_RELAY_ADDR" placeholder:"HOST:PORT" help:"SMTP server to send mail through, such as email-smtp.eu-west-1.amazonaws.com:587 for Amazon SES. It must support STARTTLS."`
	SubmissionAddr  string `name:"submission-addr" env:"PLUME_SUBMISSION_ADDR" default:"127.0.0.1:1465" help:"Address where mail apps send mail over SMTP. It must be on this machine unless --submission-proxy is set."`
	SubmissionProxy string `name:"submission-proxy" env:"PLUME_SUBMISSION_PROXY" enum:"none,plain,proxy-protocol" default:"none" help:"What handles TLS in front of --submission-addr: none, plain or proxy-protocol."`
	Hostname        string `env:"PLUME_HOSTNAME" default:"localhost" help:"Name that the SMTP servers give for themselves."`
	// Secrets are not flags, because other users on the machine can see those.
	ClientSecret    string `kong:"-"`
	DatabaseURI     string `kong:"-"`
	RelayUsername   string `kong:"-"`
	RelayPassword   string `kong:"-"`
	DatabasePrefix  string `env:"PLUME_DATABASE_PREFIX" default:"plume" help:"What the names of plume's databases begin with."`
	S3Bucket        string `name:"s3-bucket" env:"PLUME_S3_BUCKET" help:"Bucket for the raw messages."`
	S3Endpoint      string `name:"s3-endpoint" env:"PLUME_S3_ENDPOINT" placeholder:"URL" help:"URL of the object store, if it isn't AWS."`
	MaxMessageBytes int64  `env:"PLUME_MAX_MESSAGE_BYTES" default:"10485760" help:"Largest message to accept."`
	MaxMailboxBytes int64  `env:"PLUME_MAX_MAILBOX_BYTES" default:"67108864" help:"Most mail to keep for each user. Mail that does not fit is refused."`
}

func main() {
	var cfg config
	kctx := kong.Parse(&cfg,
		kong.Name("plume"),
		kong.Description("Receives mail over SMTP, serves it over IMAP and JMAP, and sends it through an SMTP relay. Without a database and a bucket, everything is lost when it stops."),
	)
	cfg.ClientSecret = os.Getenv(clientSecretVariable)
	cfg.DatabaseURI = os.Getenv(databaseURIVariable)
	cfg.RelayUsername = os.Getenv(relayUserVariable)
	cfg.RelayPassword = os.Getenv(relayPasswordVariable)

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
	backend, closeBackend, err := openBackend(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer closeBackend()
	st := store.New(backend, cfg.MaxMailboxBytes)
	users := make([]store.User, len(file.Users))
	for i, u := range file.Users {
		users[i].Address = u.Email
		if u.Sub != "" {
			users[i].Login = store.Login{Issuer: file.OIDC.Issuer, Subject: u.Sub}
		}
	}
	if err := st.SetUsers(ctx, users); err != nil {
		return err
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
	imapListener, err := listenBehindProxy(cfg.IMAPAddr, cfg.IMAPProxy, "--imap-proxy")
	if err != nil {
		return err
	}
	defer imapListener.Close()
	jmapListener, err := listenBehindProxy(cfg.JMAPAddr, cfg.JMAPProxy, "--jmap-proxy")
	if err != nil {
		return err
	}
	defer jmapListener.Close()

	smtpServer := smtpd.New(st, cfg.Hostname, cfg.MaxMessageBytes, log)
	imapServer := imapd.New(st, checker, cfg.MaxMessageBytes, log)

	jmapOptions := jmapd.Options{
		MaxMessageBytes: cfg.MaxMessageBytes,
		HTTPS:           cfg.JMAPProxy != "none",
		ForwardedFor:    cfg.JMAPProxy == "x-forwarded-for",
	}

	failed := make(chan error, 4)
	var submissionServer *smtp.Server
	if cfg.RelayAddr != "" || cfg.RelayUsername != "" || cfg.RelayPassword != "" {
		sender, err := outbound.New(outbound.Config{Addr: cfg.RelayAddr, Username: cfg.RelayUsername, Password: cfg.RelayPassword}, log)
		if err != nil {
			return fmt.Errorf("--relay-addr, %s and %s: %w", relayUserVariable, relayPasswordVariable, err)
		}
		defer sender.Close()
		submissionListener, err := listenBehindProxy(cfg.SubmissionAddr, cfg.SubmissionProxy, "--submission-proxy")
		if err != nil {
			return err
		}
		defer submissionListener.Close()
		jmapOptions.Sender = sender
		submissionServer = smtpd.NewSubmission(st, checker, sender, cfg.Hostname, cfg.MaxMessageBytes, log)
		go func() { failed <- submissionServer.Serve(submissionListener) }()
		log.Info("sending mail", "relay", cfg.RelayAddr, "submission", submissionListener.Addr())
	} else {
		log.Info("nobody can send mail, because --relay-addr is not set")
	}
	jmapServer := jmapd.New(st, checker, jmapOptions, log)

	go func() { failed <- smtpServer.Serve(smtpListener) }()
	go func() { failed <- imapServer.Serve(imapListener) }()
	go func() { failed <- jmapServer.Serve(jmapListener) }()
	log.Info("plume started", "smtp", smtpListener.Addr(), "imap", imapListener.Addr(), "jmap", jmapListener.Addr(), "users", len(file.Users))
	go cleanUp(ctx, st, log)

	select {
	case err = <-failed:
	case <-ctx.Done():
		log.Info("shutting down")
	}

	// Let messages that are being received or sent finish, and JMAP requests.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if shutdownErr := smtpServer.Shutdown(shutdownCtx); errors.Is(shutdownErr, context.DeadlineExceeded) {
		log.Warn("closed SMTP connections that were still open")
	}
	if submissionServer != nil {
		if shutdownErr := submissionServer.Shutdown(shutdownCtx); errors.Is(shutdownErr, context.DeadlineExceeded) {
			log.Warn("closed connections of mail apps that were still sending")
		}
	}
	if shutdownErr := jmapServer.Shutdown(shutdownCtx); shutdownErr != nil {
		log.Warn("closed JMAP connections that were still open")
		jmapServer.Close()
	}
	imapServer.Close()
	return err
}

// openBackend connects to where mail is kept. Call the function when done.
func openBackend(ctx context.Context, cfg config, log *slog.Logger) (store.Backend, func(), error) {
	if cfg.DatabaseURI == "" && cfg.S3Bucket == "" {
		log.Warn("mail is kept in memory, and lost when plume stops")
		return memory.New(), func() {}, nil
	}
	if cfg.DatabaseURI == "" || cfg.S3Bucket == "" {
		return store.Backend{}, nil, fmt.Errorf("to keep mail, set both %s and --s3-bucket", databaseURIVariable)
	}
	bucket, err := s3.Open(ctx, cfg.S3Bucket, cfg.S3Endpoint)
	if err != nil {
		return store.Backend{}, nil, fmt.Errorf("can't use the object store: %w", err)
	}
	db, err := mongodb.Connect(ctx, cfg.DatabaseURI, cfg.DatabasePrefix)
	if err != nil {
		return store.Backend{}, nil, fmt.Errorf("can't use the database: %w", err)
	}
	return store.Backend{Directory: db.Directory(), Meta: db.Meta(), Blobs: bucket}, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = db.Close(ctx)
	}, nil
}

// listenBehindProxy listens where only this machine or a proxy that handles TLS
// can connect. Flag is the option that says which proxy there is.
func listenBehindProxy(addr, proxy, flag string) (net.Listener, error) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	switch proxy {
	case "plain", "x-forwarded-for":
	case "proxy-protocol":
		// Connections without the header are refused.
		return &proxyproto.Listener{Listener: l}, nil
	default:
		if tcp, ok := l.Addr().(*net.TCPAddr); !ok || !tcp.IP.IsLoopback() {
			l.Close()
			return nil, fmt.Errorf("refusing to listen on %s, because plume has no TLS and app passwords would cross the network in the clear: if a proxy handles TLS, set %s", addr, flag)
		}
	}
	return l, nil
}

// cleanUp deletes the remains of old mail every hour until ctx is done. Once a
// day, it also looks for raw messages that a crash left behind.
func cleanUp(ctx context.Context, st *store.Store, log *slog.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for hour := 0; ; hour++ {
		select {
		case <-ticker.C:
			err := st.CleanUp(ctx)
			if hour%24 == 0 {
				err = errors.Join(err, st.DeleteUnusedBlobs(ctx))
			}
			if err != nil {
				log.Error("can't clean up", "err", err)
			}
		case <-ctx.Done():
			return
		}
	}
}
