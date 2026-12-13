// Package web serves the browser views of the vault, for now the live note graph.
//
// The server listens on loopback only. The page fetches /api/graph, keeps a
// Server-Sent Events stream on /events for "changed" and "focus"
// notifications, and posts to /api/open when the user clicks a note.
package web

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

const (
	debounce  = 200 * time.Millisecond
	keepalive = 15 * time.Second
)

// Node is a note (or an unresolved link target) in the graph.
type Node struct {
	ID         string   `json:"id"`   // vault-relative path with slashes; "?" + target text for unresolved targets
	Name       string   `json:"name"` // display name
	Tags       []string `json:"tags"`
	Unresolved bool     `json:"unresolved"` // link target that has no file
}

// Edge is a link from Source to Target (node IDs).
type Edge struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

// Snapshot is the whole graph as served to the browser.
type Snapshot struct {
	Nodes []Node `json:"nodes"`
	Edges []Edge `json:"edges"`
}

type event struct{ name, data string }

// Server is the graph HTTP server. The zero value is not usable; call New.
type Server struct {
	snapshot func() Snapshot
	open     func(id string)

	mu      sync.Mutex
	srv     *http.Server
	url     string
	closed  bool
	focus   string
	clients map[chan event]struct{}
	pending *time.Timer
}

// New creates a server. snapshot is called on every graph request and must be
// safe to call concurrently. open is called with the node ID when the user
// clicks a resolved node in the browser.
func New(snapshot func() Snapshot, open func(id string)) *Server {
	return &Server{
		snapshot: snapshot,
		open:     open,
		clients:  make(map[chan event]struct{}),
	}
}

// Start listens on 127.0.0.1 at a random free port and returns the base URL,
// e.g. "http://127.0.0.1:53211/". Later calls return the same URL.
func (s *Server) Start() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.url != "" {
		return s.url, nil
	}
	if s.closed {
		return "", errors.New("graph: server closed")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("graph: listen: %w", err)
	}
	s.srv = &http.Server{Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second}
	s.url = "http://" + ln.Addr().String() + "/"
	go s.srv.Serve(ln) //nolint:errcheck // returns ErrServerClosed on Close
	return s.url, nil
}

// Changed tells connected browsers that the graph changed so they refetch it.
// Calls are coalesced: at most one notification per debounce interval.
// It is a no-op when no browser is connected.
func (s *Server) Changed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.clients) == 0 || s.pending != nil {
		return
	}
	s.pending = time.AfterFunc(debounce, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.pending = nil
		s.broadcast(event{"changed", ""})
	})
}

// Focus tells browsers which note is current in the editor ("" for none).
// The last value is sent to newly connected browsers as well.
func (s *Server) Focus(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.focus == id {
		return
	}
	s.focus = id
	s.broadcast(event{"focus", id})
}

// Close shuts down the HTTP server and disconnects all browsers.
func (s *Server) Close() error {
	s.mu.Lock()
	s.closed = true
	if s.pending != nil {
		s.pending.Stop()
		s.pending = nil
	}
	for ch := range s.clients {
		close(ch)
		delete(s.clients, ch)
	}
	srv := s.srv
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Close()
}

// broadcast sends ev to every client without blocking. s.mu must be held.
func (s *Server) broadcast(ev event) {
	for ch := range s.clients {
		select {
		case ch <- ev:
		default: // client is hopelessly behind; drop
		}
	}
}

func (s *Server) handler() http.Handler {
	static, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/graph", s.handleGraph)
	mux.HandleFunc("POST /api/open", s.handleOpen)
	mux.HandleFunc("GET /events", s.handleEvents)
	mux.Handle("GET /", http.FileServerFS(static))
	return localOnly(mux)
}

// localOnly rejects requests whose Host is not a loopback name, which guards
// against DNS rebinding.
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		switch host {
		case "127.0.0.1", "localhost", "::1":
			w.Header().Set("Cache-Control", "no-store")
			next.ServeHTTP(w, r)
		default:
			http.Error(w, "forbidden host", http.StatusForbidden)
		}
	})
}

func (s *Server) handleGraph(w http.ResponseWriter, _ *http.Request) {
	snap := s.snapshot()
	if snap.Nodes == nil {
		snap.Nodes = []Node{}
	}
	if snap.Edges == nil {
		snap.Edges = []Edge{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(snap)
}

func (s *Server) handleOpen(w http.ResponseWriter, r *http.Request) {
	// Requiring JSON forces a CORS preflight for cross-origin pages.
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if req.ID == "" || strings.HasPrefix(req.ID, "?") {
		http.Error(w, "not a note", http.StatusBadRequest)
		return
	}
	if s.open != nil {
		s.open(req.ID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	ch := make(chan event, 32)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		http.Error(w, "server closed", http.StatusServiceUnavailable)
		return
	}
	s.clients[ch] = struct{}{}
	focus := s.focus
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.clients, ch)
		s.mu.Unlock()
	}()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "retry: 1000\n\n")
	writeEvent(w, event{"focus", focus})
	flusher.Flush()

	tick := time.NewTicker(keepalive)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			writeEvent(w, ev)
		case <-tick.C:
			fmt.Fprint(w, ": ping\n\n")
		}
		flusher.Flush()
	}
}

func writeEvent(w http.ResponseWriter, ev event) {
	var b strings.Builder
	b.WriteString("event: ")
	b.WriteString(ev.name)
	b.WriteByte('\n')
	for line := range strings.SplitSeq(ev.data, "\n") {
		b.WriteString("data: ")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	fmt.Fprint(w, b.String())
}
