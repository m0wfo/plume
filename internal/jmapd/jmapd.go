// Package jmapd serves the accounts of a store over JMAP: the core of RFC 8620,
// and mail from RFC 8621, including sending it.
package jmapd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/m0wfo/plume/internal/auth"
	"github.com/m0wfo/plume/internal/message"
	"github.com/m0wfo/plume/internal/store"
)

const (
	coreCapability = "urn:ietf:params:jmap:core"
	mailCapability = "urn:ietf:params:jmap:mail"
	// submissionCapability is there only if the server can send mail.
	submissionCapability = "urn:ietf:params:jmap:submission"

	sessionPath  = "/.well-known/jmap"
	apiPath      = "/jmap/api"
	uploadPath   = "/jmap/upload/"
	downloadPath = "/jmap/download/"
	eventsPath   = "/jmap/events"
)

// Limits that clients are told about.
const (
	maxRequestBytes       = 10 << 20
	maxConcurrentRequests = 8
	maxConcurrentUploads  = 4
	maxCalls              = 32
	maxObjects            = 500
)

// requestTimeout is how long a request may take to arrive. Event streams take as
// long as they like.
const requestTimeout = 5 * time.Minute

// Authenticator checks what people sign in with, as auth.Checker does. An event
// stream that is still open must be checked again at the returned time.
type Authenticator interface {
	Check(ctx context.Context, address, password string, from netip.Addr) (id store.AccountID, again time.Time, err error)
	CheckToken(ctx context.Context, token string, from netip.Addr) (id store.AccountID, email string, again time.Time, err error)
}

// Options says how a Server behaves.
type Options struct {
	// MaxMessageBytes limits messages and uploads.
	MaxMessageBytes int64
	// HTTPS means that a proxy handles TLS, so clients have to use https URLs.
	HTTPS bool
	// ForwardedFor means that the last address in X-Forwarded-For is the client's,
	// because a proxy puts it there.
	ForwardedFor bool
	// Sender sends mail. Without it, clients are not offered to.
	Sender Sender
}

// Server is a JMAP server.
type Server struct {
	http.Server
	stop context.CancelFunc

	store         *store.Store
	authenticator Authenticator
	options       Options
	log           *slog.Logger

	mu sync.Mutex
	// running counts what each account is doing at the moment.
	running map[work]int
}

type work struct {
	account store.AccountID
	kind    string
}

// New creates a JMAP server for the accounts in st. Passwords are accepted
// without TLS.
func New(st *store.Store, authenticator Authenticator, options Options, log *slog.Logger) *Server {
	ctx, stop := context.WithCancel(context.Background())
	s := &Server{
		stop:          stop,
		store:         st,
		authenticator: authenticator,
		options:       options,
		log:           log,
		running:       make(map[work]int),
	}
	mux := http.NewServeMux()
	mux.Handle("GET "+sessionPath, s.signedIn(s.serveSession))
	mux.Handle("POST "+apiPath, s.signedIn(s.serveAPI))
	mux.Handle("POST "+uploadPath+"{account}", s.signedIn(s.serveUpload))
	mux.Handle("GET "+downloadPath+"{account}/{blob}/{name}", s.signedIn(s.serveDownload))
	mux.Handle("GET "+eventsPath, s.signedIn(s.serveEvents))
	s.Server = http.Server{
		Handler:           allowOrigins(mux),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       requestTimeout,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	return s
}

// Shutdown ends the event streams, and waits for other requests until ctx is
// done.
func (s *Server) Shutdown(ctx context.Context) error {
	s.Server.RegisterOnShutdown(s.stop)
	return s.Server.Shutdown(ctx)
}

// allowOrigins lets web apps on any site use the API. That is safe because
// browsers don't add anyone's password by themselves: an app has to know it.
func allowOrigins(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Last-Event-ID")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST")
			w.Header().Set("Access-Control-Max-Age", "86400")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// user is who sent a request.
type user struct {
	id      store.AccountID
	name    string // an email address, or empty
	account *store.Account
	// check repeats the sign-in. It must be called at the time again, if the request
	// is still going on.
	check func() (again time.Time, err error)
	again time.Time
}

type handler func(w http.ResponseWriter, r *http.Request, u user)

// signedIn calls next only if the request has a working password or token.
func (s *Server) signedIn(next handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, from := r.Context(), s.clientAddr(r)
		var u user
		if address, password, ok := r.BasicAuth(); ok {
			u.name = strings.ToLower(address)
			u.check = func() (again time.Time, err error) {
				u.id, again, err = s.authenticator.Check(ctx, address, password, from)
				return again, err
			}
		} else if scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " "); strings.EqualFold(scheme, "Bearer") {
			u.check = func() (again time.Time, err error) {
				u.id, u.name, again, err = s.authenticator.CheckToken(ctx, strings.TrimSpace(token), from)
				return again, err
			}
		} else {
			unauthorized(w)
			return
		}
		var err error
		if u.again, err = u.check(); err == nil {
			u.account, err = s.store.Open(ctx, u.id)
		}
		switch {
		case errors.Is(err, auth.ErrRefused):
			unauthorized(w)
		case err != nil:
			if !errors.Is(err, auth.ErrUnavailable) {
				s.log.Error("can't open an account", "account", u.id, "err", err)
			}
			w.Header().Set("Retry-After", "60")
			writeProblem(w, problem{Type: "about:blank", Status: http.StatusServiceUnavailable, Detail: "Can't sign you in now, try again later"})
		default:
			next(w, r, u)
		}
	})
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Add("WWW-Authenticate", `Basic realm="plume", charset="UTF-8"`)
	w.Header().Add("WWW-Authenticate", `Bearer realm="plume"`)
	writeProblem(w, problem{Type: "about:blank", Status: http.StatusUnauthorized, Detail: "Wrong address, app password or token"})
}

// clientAddr returns the client's address, or the zero Addr if it isn't known.
func (s *Server) clientAddr(r *http.Request) netip.Addr {
	if s.options.ForwardedFor {
		// The client can send this too, but the proxy adds what it sees at the end.
		all := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		last := strings.TrimSpace(all[len(all)-1])
		if addr, err := netip.ParseAddr(last); err == nil {
			return addr.Unmap()
		}
		addr, _ := netip.ParseAddrPort(last) // some proxies add the port
		return addr.Addr().Unmap()
	}
	addr, _ := netip.ParseAddrPort(r.RemoteAddr)
	return addr.Addr().Unmap()
}

// begin counts something that an account does, unless it already does as much as
// it may. Call the function when it is done.
func (s *Server) begin(id store.AccountID, kind string, limit int) (end func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := work{id, kind}
	if s.running[w] >= limit {
		return nil, false
	}
	s.running[w]++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.running[w]--; s.running[w] == 0 {
			delete(s.running, w)
		}
	}, true
}

// problem is an error for a whole request, as in RFC 7807.
type problem struct {
	Type   string `json:"type"`
	Status int    `json:"status"`
	Detail string `json:"detail,omitempty"`
	Limit  string `json:"limit,omitempty"`
}

func writeProblem(w http.ResponseWriter, p problem) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(p.Status)
	_ = json.MarshalWrite(w, p)
}

func limitProblem(status int, limit string) problem {
	return problem{Type: "urn:ietf:params:jmap:error:limit", Status: status, Limit: limit, Detail: "Too much at once"}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, v, json.Deterministic(true)) // it fails if the client is gone
}

func (s *Server) serveSession(w http.ResponseWriter, r *http.Request, u user) {
	base := "http://" + r.Host
	if s.options.HTTPS {
		base = "https://" + r.Host
	}
	session := s.session(u)
	session["apiUrl"] = base + apiPath
	session["uploadUrl"] = base + uploadPath + "{accountId}"
	session["downloadUrl"] = base + downloadPath + "{accountId}/{blobId}/{name}?type={type}"
	session["eventSourceUrl"] = base + eventsPath + "?types={types}&closeafter={closeafter}&ping={ping}"
	writeJSON(w, http.StatusOK, session)
}

// sessionState changes when anything in the session does, apart from the URLs.
// None of it depends on anything but the settings and the user.
func (s *Server) sessionState() string {
	return fmt.Sprintf("1-%d-%t", s.options.MaxMessageBytes, s.options.Sender != nil)
}

type object = map[string]any

func (s *Server) session(u user) object {
	mail := object{
		"maxMailboxesPerEmail":       nil,
		"maxMailboxDepth":            nil,
		"maxSizeMailboxName":         store.MaxMailboxName,
		"maxSizeAttachmentsPerEmail": s.options.MaxMessageBytes / 4 * 3, // as base64 makes them larger
		"emailQuerySortOptions":      emailSortProperties,
		"mayCreateTopLevelMailbox":   true,
	}
	capabilities := object{
		coreCapability: object{
			"maxSizeUpload":         s.options.MaxMessageBytes,
			"maxConcurrentUpload":   maxConcurrentUploads,
			"maxSizeRequest":        maxRequestBytes,
			"maxConcurrentRequests": maxConcurrentRequests,
			"maxCallsInRequest":     maxCalls,
			"maxObjectsInGet":       maxObjects,
			"maxObjectsInSet":       maxObjects,
			"collationAlgorithms":   []string{},
		},
		mailCapability: object{},
	}
	accountCapabilities := object{mailCapability: mail}
	primary := object{mailCapability: u.id}
	if s.options.Sender != nil {
		capabilities[submissionCapability] = object{}
		accountCapabilities[submissionCapability] = object{"maxDelayedSend": 0, "submissionExtensions": object{}}
		primary[submissionCapability] = u.id
	}
	return object{
		"capabilities": capabilities,
		"accounts": object{string(u.id): object{
			"name":                u.name,
			"isPersonal":          true,
			"isReadOnly":          false,
			"accountCapabilities": accountCapabilities,
		}},
		"primaryAccounts": primary,
		"username":        u.name,
		"state":           s.sessionState(),
	}
}

// checkAccount answers the request if it is about an account that isn't the user's.
func checkAccount(w http.ResponseWriter, r *http.Request, u user) bool {
	if r.PathValue("account") == string(u.id) {
		return true
	}
	writeProblem(w, problem{Type: "about:blank", Status: http.StatusNotFound, Detail: "No such account"})
	return false
}

func (s *Server) serveUpload(w http.ResponseWriter, r *http.Request, u user) {
	if !checkAccount(w, r, u) {
		return
	}
	end, ok := s.begin(u.id, "upload", maxConcurrentUploads)
	if !ok {
		writeProblem(w, limitProblem(http.StatusTooManyRequests, "maxConcurrentUpload"))
		return
	}
	defer end()
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.options.MaxMessageBytes))
	if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
		writeProblem(w, limitProblem(http.StatusRequestEntityTooLarge, "maxSizeUpload"))
		return
	} else if err != nil {
		return // the client is gone
	}
	id, err := u.account.Upload(r.Context(), data)
	if err != nil {
		s.failed(w, u, "can't store an upload", err)
		return
	}
	mediaType := r.Header.Get("Content-Type")
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	writeJSON(w, http.StatusOK, object{"accountId": u.id, "blobId": id, "type": mediaType, "size": len(data)})
}

func (s *Server) serveDownload(w http.ResponseWriter, r *http.Request, u user) {
	if !checkAccount(w, r, u) {
		return
	}
	data, err := readBlob(r.Context(), u.account, r.PathValue("blob"))
	if errors.Is(err, store.ErrNoBlob) {
		writeProblem(w, problem{Type: "about:blank", Status: http.StatusNotFound, Detail: "No such blob"})
		return
	} else if err != nil {
		s.failed(w, u, "can't read a blob", err)
		return
	}
	mediaType := r.URL.Query().Get("type")
	if _, _, err := mime.ParseMediaType(mediaType); err != nil {
		mediaType = "application/octet-stream"
	}
	h := w.Header()
	h.Set("Content-Type", mediaType)
	h.Set("Content-Length", fmt.Sprint(len(data)))
	h.Set("Cache-Control", "private, immutable, max-age=31536000")
	// Anyone can send an HTML file. Browsers must not run it as a part of this site.
	h.Set("Content-Disposition", "attachment; filename*=UTF-8''"+strings.ReplaceAll(url.QueryEscape(r.PathValue("name")), "+", "%20"))
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(data)
}

// failed answers a request that failed through no fault of the client.
func (s *Server) failed(w http.ResponseWriter, u user, what string, err error) {
	s.log.Error(what, "account", u.id, "err", err)
	writeProblem(w, problem{Type: "about:blank", Status: http.StatusInternalServerError, Detail: "Try again later"})
}

// maxBlobDepth limits how many messages inside each other a blob ID can go
// through.
const maxBlobDepth = 8

// readBlob returns a raw message, an upload, or the content of a part in one of
// them, whose ID is that of the message, a dash and that of the part. It returns
// store.ErrNoBlob if there is none.
func readBlob(ctx context.Context, account *store.Account, id string) ([]byte, error) {
	path := strings.Split(id, "-")
	if len(path) > maxBlobDepth {
		return nil, store.ErrNoBlob
	}
	r, err := account.Blob(ctx, store.BlobID(path[0]))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	for _, partID := range path[1:] {
		part := message.Parse(data).Find(partID)
		if part == nil {
			return nil, store.ErrNoBlob
		}
		data, _ = part.Content()
	}
	return data, nil
}

// stateString returns a state as clients see it.
func stateString(s store.State) string {
	if s.Base != 0 {
		return fmt.Sprintf("%s-%d-%d", s.History, s.ModSeq, s.Base)
	}
	return fmt.Sprintf("%s-%d", s.History, s.ModSeq)
}

// parseState returns false if the server has never given out such a state.
func parseState(s string) (store.State, bool) {
	var state store.State
	history, numbers, _ := strings.Cut(s, "-")
	state.History = history
	modSeq, base, hasBase := strings.Cut(numbers, "-")
	for _, n := range []struct {
		text string
		to   *store.ModSeq
	}{{modSeq, &state.ModSeq}, {base, &state.Base}} {
		if n.to == &state.Base && !hasBase {
			break
		}
		v, err := strconv.ParseInt(n.text, 10, 64)
		if err != nil || v <= 0 {
			return store.State{}, false
		}
		*n.to = store.ModSeq(v)
	}
	return state, state.Base <= state.ModSeq
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
