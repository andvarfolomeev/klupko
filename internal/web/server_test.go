package web

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func testSnapshot() Snapshot {
	return Snapshot{
		Nodes: []Node{
			{ID: "a.md", Name: "a", Tags: []string{"x"}},
			{ID: "dir/b.md", Name: "b"},
			{ID: "?missing", Name: "missing", Unresolved: true},
		},
		Edges: []Edge{{Source: "a.md", Target: "dir/b.md"}, {Source: "a.md", Target: "?missing"}},
	}
}

func TestGraph(t *testing.T) {
	ts := httptest.NewServer(New(Config{Graph: testSnapshot}).handler())
	defer ts.Close()

	res, err := http.Get(ts.URL + "/api/graph")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	var got Snapshot
	if err := json.NewDecoder(res.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if len(got.Nodes) != 3 || len(got.Edges) != 2 || !got.Nodes[2].Unresolved || got.Nodes[1].ID != "dir/b.md" {
		t.Fatalf("unexpected snapshot: %+v", got)
	}
}

func TestGraphEmpty(t *testing.T) {
	ts := httptest.NewServer(New(Config{Graph: func() Snapshot { return Snapshot{} }}).handler())
	defer ts.Close()

	res, err := http.Get(ts.URL + "/api/graph")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if got := strings.TrimSpace(string(body)); got != `{"nodes":[],"edges":[]}` {
		t.Fatalf("body = %s", got)
	}
}

func TestIndex(t *testing.T) {
	ts := httptest.NewServer(New(Config{Graph: testSnapshot}).handler())
	defer ts.Close()

	for _, path := range []string{"/", "/?focus=a.md", "/app.js", "/style.css"} {
		res, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusOK || len(body) == 0 {
			t.Errorf("%s: status %d, %d bytes", path, res.StatusCode, len(body))
		}
		if path == "/" && !strings.Contains(string(body), "<title>klupko</title>") {
			t.Errorf("index has no title")
		}
	}
}

func TestOpen(t *testing.T) {
	var (
		mu     sync.Mutex
		opened []string
	)
	s := New(Config{Graph: testSnapshot, Open: func(id string) {
		mu.Lock()
		opened = append(opened, id)
		mu.Unlock()
	}})
	ts := httptest.NewServer(s.handler())
	defer ts.Close()

	post := func(ctype, body string) int {
		t.Helper()
		res, err := http.Post(ts.URL+"/api/open", ctype, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}

	if code := post("application/json", `{"id":"dir/b.md"}`); code != http.StatusNoContent {
		t.Fatalf("open: status %d", code)
	}
	if code := post("application/json", `{"id":"?missing"}`); code != http.StatusBadRequest {
		t.Errorf("unresolved: status %d", code)
	}
	if code := post("text/plain", `{"id":"a.md"}`); code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain: status %d", code)
	}
	if code := post("application/json", `nope`); code != http.StatusBadRequest {
		t.Errorf("bad json: status %d", code)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(opened) != 1 || opened[0] != "dir/b.md" {
		t.Fatalf("opened = %v", opened)
	}
}

func TestForeignHost(t *testing.T) {
	ts := httptest.NewServer(New(Config{Graph: testSnapshot}).handler())
	defer ts.Close()

	req, _ := http.NewRequest("GET", ts.URL+"/api/graph", nil)
	req.Host = "evil.example"
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d", res.StatusCode)
	}
}

type sse struct {
	name, data string
}

// readEvents parses an SSE stream into ch until it ends.
func readEvents(r io.Reader, ch chan<- sse) {
	defer close(ch)
	var ev sse
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if ev.name != "" {
				ch <- ev
			}
			ev = sse{}
		case strings.HasPrefix(line, "event: "):
			ev.name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			ev.data = strings.TrimPrefix(line, "data: ")
		}
	}
}

func next(t *testing.T, ch <-chan sse) sse {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("stream closed")
		}
		return ev
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for event")
	}
	return sse{}
}

func TestEvents(t *testing.T) {
	s := New(Config{Graph: testSnapshot})
	s.Changed() // before any client: no-op, must not panic
	s.Focus("a.md")

	url, err := s.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if again, _ := s.Start(); again != url {
		t.Fatalf("Start returned %q then %q", url, again)
	}
	if !strings.HasPrefix(url, "http://127.0.0.1:") || !strings.HasSuffix(url, "/") {
		t.Fatalf("url = %q", url)
	}

	res, err := http.Get(url + "events")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type = %q", ct)
	}
	ch := make(chan sse, 16)
	go readEvents(res.Body, ch)

	if ev := next(t, ch); ev != (sse{"focus", "a.md"}) {
		t.Fatalf("initial event = %+v", ev)
	}

	s.Focus("dir/b.md")
	if ev := next(t, ch); ev != (sse{"focus", "dir/b.md"}) {
		t.Fatalf("focus event = %+v", ev)
	}

	// A burst of changes is coalesced into one event.
	for range 10 {
		s.Changed()
	}
	if ev := next(t, ch); ev.name != "changed" {
		t.Fatalf("changed event = %+v", ev)
	}
	select {
	case ev := <-ch:
		t.Fatalf("unexpected extra event %+v", ev)
	case <-time.After(2 * debounce):
	}

	s.Focus("")
	if ev := next(t, ch); ev != (sse{"focus", ""}) {
		t.Fatalf("clear focus event = %+v", ev)
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for range ch { // stream must end after Close
	}
}

func TestPreviewAndFile(t *testing.T) {
	dir := t.TempDir()
	img := dir + "/pic.png"
	if err := os.WriteFile(img, []byte("\x89PNG fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	var opened []string
	s := New(Config{
		Preview: func(doc string) (Page, error) {
			if doc != "file:///a.md" {
				return Page{}, ErrNotFound
			}
			return Page{Doc: doc, Title: "A", HTML: "<p>hi</p>"}, nil
		},
		OpenDoc: func(doc string) error { opened = append(opened, doc); return nil },
		File:    func(p string) (string, bool) { return p, p == img },
	})
	ts := httptest.NewServer(s.handler())
	defer ts.Close()

	get := func(path string, hdr ...string) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", ts.URL+path, nil)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		res, err := http.DefaultTransport.RoundTrip(req) // no transparent gzip
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res, string(b)
	}

	res, body := get("/api/preview?doc=" + neturl.QueryEscape("file:///a.md"))
	var page Page
	if res.StatusCode != 200 || json.Unmarshal([]byte(body), &page) != nil || page.HTML != "<p>hi</p>" {
		t.Fatalf("preview: %d %s", res.StatusCode, body)
	}
	if res, _ := get("/api/preview?doc=file:///b.md"); res.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown doc: %d", res.StatusCode)
	}

	if res, body := get("/file?path=" + neturl.QueryEscape(img)); res.StatusCode != 200 || body != "\x89PNG fake" || res.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("file: %d %q %v", res.StatusCode, body, res.Header)
	}
	if res, _ := get("/file?path=" + neturl.QueryEscape(dir+"/other.png")); res.StatusCode != http.StatusNotFound {
		t.Fatalf("refused file: %d", res.StatusCode)
	}

	// Vendored scripts are stored gzipped and served either way.
	res, body = get("/vendor/katex/katex.min.js", "Accept-Encoding", "gzip")
	if res.StatusCode != 200 || res.Header.Get("Content-Encoding") != "gzip" || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/javascript") {
		t.Fatalf("gzip asset: %d %v", res.StatusCode, res.Header)
	}
	res, body = get("/vendor/katex/katex.min.js")
	if res.StatusCode != 200 || res.Header.Get("Content-Encoding") != "" || !strings.Contains(body, "katex") {
		t.Fatalf("plain asset: %d %v", res.StatusCode, res.Header)
	}
	if res, body := get("/preview.html"); res.StatusCode != 200 || !strings.Contains(body, "preview.js") {
		t.Fatalf("preview page: %d", res.StatusCode)
	}

	r, err := http.Post(ts.URL+"/api/open", "application/json", strings.NewReader(`{"doc":"file:///a.md"}`))
	if err != nil || r.StatusCode != http.StatusNoContent || len(opened) != 1 || opened[0] != "file:///a.md" {
		t.Fatalf("open doc: %v %v %v", r, err, opened)
	}
}

func TestCursorEvent(t *testing.T) {
	s := New(Config{})
	s.Cursor("file:///a.md", 3)
	url, err := s.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	res, err := http.Get(url + "events")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	ch := make(chan sse, 16)
	go readEvents(res.Body, ch)
	next(t, ch) // focus
	if ev := next(t, ch); ev != (sse{"cursor", `{"doc":"file:///a.md","line":3}`}) {
		t.Fatalf("initial cursor = %+v", ev)
	}
	s.Cursor("file:///a.md", 3) // unchanged: no event
	s.Cursor("file:///b.md", -1)
	if ev := next(t, ch); ev != (sse{"cursor", `{"doc":"file:///b.md","line":-1}`}) {
		t.Fatalf("cursor = %+v", ev)
	}
}
