package jmapd

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// pollInterval is how often to look for changes that other plume processes have
	// made.
	pollInterval = 5 * time.Second
	minPing      = 5 * time.Second
	maxPing      = 15 * time.Minute
	// maxStreams limits the event streams of an account.
	maxStreams = 50
	// writeTimeout is how long a client may take to read an event.
	writeTimeout = 30 * time.Second
)

// pushTypes are what clients can hear about. All of them have the state of the
// account.
var pushTypes = []string{"Email", "Mailbox", "Thread"}

// serveEvents tells the client whenever the account changes, as in RFC 8620
// section 7.3.
func (s *Server) serveEvents(w http.ResponseWriter, r *http.Request, u user) {
	query := r.URL.Query()
	types := pushTypes
	if want := query.Get("types"); want != "*" && want != "" {
		types = nil
		for _, name := range strings.Split(want, ",") {
			if slices.Contains(pushTypes, name) {
				types = append(types, name)
			}
		}
	}
	seconds, err := strconv.Atoi(query.Get("ping"))
	if err != nil && query.Has("ping") || seconds < 0 {
		writeProblem(w, problem{Type: "about:blank", Status: http.StatusBadRequest, Detail: "ping has to be a number of seconds"})
		return
	}
	end, ok := s.begin(u.id, "events", maxStreams)
	if !ok {
		writeProblem(w, limitProblem(http.StatusTooManyRequests, "maxConcurrentRequests"))
		return
	}
	defer end()

	changed, stop := u.account.Watch()
	defer stop()
	state, err := u.account.State(r.Context())
	if err != nil {
		s.failed(w, u, "can't read an account", err)
		return
	}
	told := stateString(state)

	stream := http.NewResponseController(w)
	_ = stream.SetReadDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no") // for nginx
	send := func(format string, args ...any) bool {
		_ = stream.SetWriteDeadline(time.Now().Add(writeTimeout))
		_, err := fmt.Fprintf(w, format, args...)
		return err == nil && stream.Flush() == nil
	}
	if !send(": connected\n\n") {
		return
	}

	// A ping comes only if nothing else did.
	var ping *time.Ticker
	var pings <-chan time.Time
	interval := min(max(time.Duration(seconds)*time.Second, minPing), maxPing)
	if seconds > 0 {
		ping = time.NewTicker(interval)
		defer ping.Stop()
		pings = ping.C
	}
	poll := time.NewTicker(pollInterval)
	defer poll.Stop()
	signIn := time.NewTimer(time.Until(u.again))
	defer signIn.Stop()

	// A client that was here before may have missed something.
	last := r.Header.Get("Last-Event-ID")
	missed := last != "" && last != told
	for {
		if !missed {
			select {
			case <-r.Context().Done():
				return
			case <-pings:
				if !send("event: ping\ndata: {\"interval\":%d}\n\n", int(interval.Seconds())) {
					return
				}
				continue
			case <-signIn.C:
				again, err := u.check()
				if err != nil {
					return // the client connects again, and learns why
				}
				signIn.Reset(time.Until(again))
				continue
			case <-changed:
			case <-poll.C:
			}
			state, err := u.account.State(r.Context())
			if err != nil {
				s.log.Error("can't read an account", "account", u.id, "err", err)
				return
			}
			if stateString(state) == told {
				continue
			}
			told = stateString(state)
		}
		missed = false
		if len(types) == 0 {
			continue
		}
		states := make(map[string]string)
		for _, name := range types {
			states[name] = told
		}
		data, err := json.Marshal(object{"@type": "StateChange", "changed": object{string(u.id): states}}, json.Deterministic(true))
		if err != nil || !send("event: state\nid: %s\ndata: %s\n\n", told, data) {
			return
		}
		if query.Get("closeafter") == "state" {
			return
		}
		if ping != nil {
			ping.Reset(interval)
		}
	}
}
