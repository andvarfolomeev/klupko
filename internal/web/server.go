// Package web serves the browser views of the vault: the live note graph and
// the markdown preview.
//
// The server listens on loopback only. Pages keep a Server-Sent Events stream
// on /events for "changed" (refetch), "focus" (the note the editor is in, for
// the graph) and "cursor" (the document and line the editor is at, for the
// preview), and post to /api/open to show a note in the editor.
package web

import (
	"compress/gzip"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

const (
	debounce  = 120 * time.Millisecond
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

// Page is a rendered document for the preview.
type Page struct {
	Doc   string `json:"doc"`   // document URI
	Title string `json:"title"` // for the tab
	Path  string `json:"path"`  // for the header: vault path or file path
	HTML  string `json:"html"`
}

// ErrNotFound is returned by Config.Preview for documents it does not know.
var ErrNotFound = errors.New("document not found")

// Config connects the server to the language server. All functions may be
// called concurrently; any of them may be nil.
type Config struct {
	Graph   func() Snapshot                // the graph, on every request
	Open    func(id string)                // a graph node was clicked
	Preview func(doc string) (Page, error) // render a document by URI
	OpenDoc func(doc string) error         // a link in the preview was clicked
	// File returns the file system path to serve for a /file request, and
	// whether it may be served at all.
	File func(p string) (string, bool)
}

type event struct{ name, data string }

// Server is the web server. The zero value is not usable; call New.
type Server struct {
	cfg Config

	mu      sync.Mutex
	srv     *http.Server
	url     string
	closed  bool
	focus   string
	cursor  string // last "cursor" event data
	clients map[chan event]struct{}
	pending *time.Timer
}

// New creates a server.
func New(cfg Config) *Server {
	return &Server{cfg: cfg, clients: make(map[chan event]struct{})}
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
		return "", errors.New("web: server closed")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("web: listen: %w", err)
	}
	s.srv = &http.Server{Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second}
	s.url = "http://" + ln.Addr().String() + "/"
	go s.srv.Serve(ln) //nolint:errcheck // returns ErrServerClosed on Close
	return s.url, nil
}

// Changed tells connected browsers that notes changed so they refetch.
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

// Cursor tells browsers which document the editor is in and on which line
// (zero-based; -1 if unknown). The last value is sent to newly connected browsers.
func (s *Server) Cursor(doc string, line int) {
	b, _ := json.Marshal(struct {
		Doc  string `json:"doc"`
		Line int    `json:"line"`
	}{doc, line})
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cursor == string(b) {
		return
	}
	s.cursor = string(b)
	s.broadcast(event{"cursor", s.cursor})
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
	mux.HandleFunc("GET /api/preview", s.handlePreview)
	mux.HandleFunc("POST /api/open", s.handleOpen)
	mux.HandleFunc("GET /events", s.handleEvents)
	mux.HandleFunc("GET /file", s.handleFile)
	mux.Handle("GET /", staticHandler(static))
	return localOnly(mux)
}

// staticHandler serves the embedded pages. A file stored as name.gz is served
// for name, compressed when the browser accepts it.
func staticHandler(static fs.FS) http.Handler {
	files := http.FileServerFS(static)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		f, err := static.Open(name + ".gz")
		if err != nil {
			files.ServeHTTP(w, r)
			return
		}
		defer f.Close()
		if ct := mime.TypeByExtension(path.Ext(name)); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		// The assets are versioned with the binary.
		w.Header().Set("Cache-Control", "max-age=86400")
		w.Header().Set("Vary", "Accept-Encoding")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = io.Copy(w, f)
			return
		}
		zr, err := gzip.NewReader(f)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = io.Copy(w, zr)
	})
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

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) handleGraph(w http.ResponseWriter, _ *http.Request) {
	var snap Snapshot
	if s.cfg.Graph != nil {
		snap = s.cfg.Graph()
	}
	if snap.Nodes == nil {
		snap.Nodes = []Node{}
	}
	if snap.Edges == nil {
		snap.Edges = []Edge{}
	}
	writeJSON(w, snap)
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	doc := r.URL.Query().Get("doc")
	if doc == "" || s.cfg.Preview == nil {
		http.Error(w, "no document", http.StatusBadRequest)
		return
	}
	page, err := s.cfg.Preview(doc)
	switch {
	case errors.Is(err, ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	default:
		writeJSON(w, page)
	}
}

func (s *Server) handleFile(w http.ResponseWriter, r *http.Request) {
	p, ok := "", false
	if s.cfg.File != nil {
		p, ok = s.cfg.File(r.URL.Query().Get("path"))
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	// Revalidate, so edited images show up, but let the browser keep a copy.
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, st.Name(), st.ModTime(), f)
}

func (s *Server) handleOpen(w http.ResponseWriter, r *http.Request) {
	// Requiring JSON forces a CORS preflight for cross-origin pages.
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
		return
	}
	var req struct {
		ID  string `json:"id"`  // graph node
		Doc string `json:"doc"` // document URI
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	switch {
	case req.Doc != "":
		if s.cfg.OpenDoc != nil {
			if err := s.cfg.OpenDoc(req.Doc); err != nil {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
		}
	case req.ID == "" || strings.HasPrefix(req.ID, "?"):
		http.Error(w, "not a note", http.StatusBadRequest)
		return
	case s.cfg.Open != nil:
		s.cfg.Open(req.ID)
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
	focus, cursor := s.focus, s.cursor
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
	if cursor != "" {
		writeEvent(w, event{"cursor", cursor})
	}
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
