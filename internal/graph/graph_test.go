package graph

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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
	ts := httptest.NewServer(New(testSnapshot, nil).handler())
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
	ts := httptest.NewServer(New(func() Snapshot { return Snapshot{} }, nil).handler())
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
	ts := httptest.NewServer(New(testSnapshot, nil).handler())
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
	s := New(testSnapshot, func(id string) {
		mu.Lock()
		opened = append(opened, id)
		mu.Unlock()
	})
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
	ts := httptest.NewServer(New(testSnapshot, nil).handler())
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
	s := New(testSnapshot, nil)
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
