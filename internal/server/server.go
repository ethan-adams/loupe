// Package server mounts Loupe's HTTP surface: the GraphQL subgraph and its
// playground for typed reads, and a Server-Sent Events endpoint for the live
// trace. The split is deliberate: typed, low-rate reads go through GraphQL (and
// federate); the high-rate step stream does not, it goes over SSE, which a
// browser reads with a one-line EventSource.
//
// There is no authentication. Anyone who can reach the server can read every
// run and enqueue new ones, so `loupe serve` binds to localhost by default. The
// limits here (body sizes, task length, query complexity, open streams, server
// timeouts) keep one client from exhausting the process; they are not access
// control. No CORS headers are sent, so browsers keep other sites from reading
// responses, and POST /runs requires a JSON content type so a plain cross-site
// form cannot submit one.
//
// Those browser rules only hold while the browser thinks it is talking to a
// different site. A page can point its own domain name at 127.0.0.1 (DNS
// rebinding) and then it is the same site as far as the browser can tell. So
// every request must name a host this server answers to: localhost, an IP
// address, or a name passed to New. A rebound request still carries the
// attacker's domain in its Host header and is refused.
package server

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/ethan-adams/loupe/internal/gql"
	"github.com/ethan-adams/loupe/internal/run"
	"github.com/ethan-adams/loupe/internal/store"
	"github.com/ethan-adams/loupe/internal/trace"
)

//go:embed ui.html
var uiHTML []byte

const (
	maxEnqueueBody = 16 << 10 // POST /runs body
	maxTaskLen     = 2000     // characters in a task
	maxGraphQLBody = 64 << 10 // POST /graphql body
	maxStreams     = 256      // concurrent SSE connections per process
	streamMaxAge   = 30 * time.Minute
	keepAlive      = 15 * time.Second
)

// New returns the HTTP handler for the whole surface. Requests must be
// addressed to localhost or an IP address; allowHosts adds other host names
// (without a port) the server may be reached by.
func New(st store.Store, hub *trace.Hub, allowHosts ...string) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/graphql", http.MaxBytesHandler(gql.NewServer(st), maxGraphQLBody))
	mux.Handle("/graphql/playground", gql.PlaygroundHandler())
	mux.HandleFunc("GET /runs/{id}/stream", streamRun(st, hub, make(chan struct{}, maxStreams)))
	mux.HandleFunc("POST /runs", enqueue(st))
	mux.HandleFunc("GET /{$}", ui)
	return securityHeaders(hostGuard(mux, allowHosts))
}

// hostGuard refuses requests whose Host header is a name this server was not
// told about. IP addresses and localhost are always fine: a web page cannot
// make a browser send those for a domain it controls.
func hostGuard(next http.Handler, allowHosts []string) http.Handler {
	allowed := map[string]bool{"localhost": true}
	for _, h := range allowHosts {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			allowed[h] = true
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
		if !allowed[host] && net.ParseIP(host) == nil {
			http.Error(w, "host not allowed. Start loupe serve with --allow-host to add it", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// NewHTTPServer wraps a handler in an http.Server with timeouts, so slow or
// stalled clients cannot hold connections open indefinitely. The write timeout
// does not apply to the SSE stream, which clears it per request.
func NewHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// enqueue submits a new run. The body may be {"task": "..."}; an empty body
// enqueues the default fix-a-failing-test task. It responds with {"id": "..."}.
func enqueue(st store.Store) http.HandlerFunc {
	const defaultTask = "Make the failing test in this repo pass."
	return func(w http.ResponseWriter, r *http.Request) {
		if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct != "application/json" {
			http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxEnqueueBody)
		var body struct {
			Task string `json:"task"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "body must be JSON like {\"task\": \"...\"}", http.StatusBadRequest)
			return
		}
		body.Task = strings.TrimSpace(body.Task)
		if body.Task == "" {
			body.Task = defaultTask
		}
		if n := len([]rune(body.Task)); n > maxTaskLen {
			http.Error(w, fmt.Sprintf("task is %d characters; the limit is %d", n, maxTaskLen), http.StatusBadRequest)
			return
		}
		id, err := st.Enqueue(r.Context(), body.Task)
		if err != nil {
			http.Error(w, "could not enqueue the run", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
	}
}

// streamRun streams one run's trace events as they happen. It replays the run's
// history first (so a late watcher catches up), then delivers live events, and
// closes when the run ends. A finished run this process no longer holds is
// replayed from the store. Unknown ids are a 404, so viewers cannot make the
// hub hold streams for runs that do not exist.
func streamRun(st store.Store, hub *trace.Hub, slots chan struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		id := r.PathValue("id")
		stored, err := st.Get(r.Context(), id)
		if errors.Is(err, store.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, "could not load the run", http.StatusInternalServerError)
			return
		}

		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			http.Error(w, "too many open streams", http.StatusServiceUnavailable)
			return
		}

		// A stream lives longer than the server's write timeout allows.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		terminal := stored.Status == run.StatusSucceeded || stored.Status == run.StatusFailed
		if terminal && !hub.Live(id) {
			replayStored(w, stored)
			flusher.Flush()
			return
		}

		events, cancel := hub.Subscribe(id)
		defer cancel()
		flusher.Flush() // send headers so the client's connection opens

		ctx := r.Context()
		ping := time.NewTicker(keepAlive)
		defer ping.Stop()
		maxAge := time.NewTimer(streamMaxAge)
		defer maxAge.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-maxAge.C:
				return // the browser's EventSource reconnects
			case <-ping.C:
				fmt.Fprint(w, ": keep-alive\n\n")
				flusher.Flush()
			case e, ok := <-events:
				if !ok {
					return
				}
				writeEvent(w, e)
				flusher.Flush()
				if e.Type == trace.RunEnded {
					return
				}
			}
		}
	}
}

// replayStored sends a finished run from the store as the same events a live
// viewer would have seen.
func replayStored(w io.Writer, r *run.Run) {
	writeEvent(w, trace.Event{Type: trace.RunStarted, RunID: r.ID, Task: r.Task, Status: run.StatusRunning})
	for _, s := range r.Steps {
		writeEvent(w, trace.Event{Type: trace.StepAdded, RunID: r.ID, Step: s})
	}
	writeEvent(w, trace.Event{Type: trace.RunEnded, RunID: r.ID, Status: r.Status, Error: r.Error})
}

func writeEvent(w io.Writer, e trace.Event) {
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	fmt.Fprintf(w, "data: %s\n\n", b)
}

// ui serves the control room: a self-contained page that lists runs, starts new
// ones, and renders a run's steps live as they stream in.
func ui(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(uiHTML)
}
