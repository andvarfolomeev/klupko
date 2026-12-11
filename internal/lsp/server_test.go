package lsp

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// client drives a Server over pipes like an editor would.
type client struct {
	t     *testing.T
	c     *conn
	root  string
	mu    sync.Mutex
	diags map[string][]Diagnostic
	got   chan struct{}
}

func start(t *testing.T) *client {
	t.Helper()
	root := t.TempDir()
	copyDir(t, "../../testdata/vault", root)
	root, _ = filepath.EvalSymlinks(root)

	sr, cw := io.Pipe()
	cr, sw := io.Pipe()
	go func() { _ = Serve(sr, sw); sw.Close() }()
	cl := &client{t: t, c: newConn(cr, cw), root: root, diags: map[string][]Diagnostic{}, got: make(chan struct{}, 100)}
	go cl.loop()
	t.Cleanup(func() {
		_ = cl.c.notify("exit", nil)
		cw.Close()
	})

	var init map[string]any
	cl.call("initialize", map[string]any{
		"rootUri": pathToURI(root),
		"capabilities": map[string]any{
			"workspace": map[string]any{"workspaceEdit": map[string]any{"resourceOperations": []string{"create", "rename"}}},
		},
	}, &init)
	if init["capabilities"] == nil {
		t.Fatalf("initialize: %v", init)
	}
	_ = cl.c.notify("initialized", map[string]any{})
	return cl
}

func (cl *client) loop() {
	for {
		m, err := cl.c.read()
		if err != nil {
			cl.c.closePending()
			return
		}
		if cl.c.deliver(m) {
			continue
		}
		switch {
		case m.Method == "textDocument/publishDiagnostics":
			var p struct {
				URI         string
				Diagnostics []Diagnostic
			}
			_ = json.Unmarshal(m.Params, &p)
			cl.mu.Lock()
			cl.diags[p.URI] = p.Diagnostics
			cl.mu.Unlock()
			cl.got <- struct{}{}
		case m.ID != nil: // requests from the server (registerCapability, ...)
			_ = cl.c.reply(m.ID, nil, nil)
		}
	}
}

func (cl *client) call(method string, params, result any) {
	cl.t.Helper()
	if err := cl.c.call(method, params, result); err != nil {
		cl.t.Fatalf("%s: %v", method, err)
	}
}

func (cl *client) uri(rel string) string { return pathToURI(filepath.Join(cl.root, rel)) }

func (cl *client) open(rel string) string {
	cl.t.Helper()
	b, err := os.ReadFile(filepath.Join(cl.root, rel))
	if err != nil {
		cl.t.Fatal(err)
	}
	cl.openText(rel, string(b))
	return string(b)
}

func (cl *client) openText(rel, text string) {
	_ = cl.c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": cl.uri(rel), "languageId": "markdown", "version": 1, "text": text}})
	select {
	case <-cl.got:
	case <-time.After(2 * time.Second):
		cl.t.Fatal("no diagnostics")
	}
}

func pos(rel string, line, char int, uri func(string) string) map[string]any {
	return map[string]any{"textDocument": map[string]any{"uri": uri(rel)}, "position": map[string]any{"line": line, "character": char}}
}

// find returns the position of the first occurrence of sub in text, plus offset.
func find(t *testing.T, text, sub string, offset int) (int, int) {
	t.Helper()
	for i, line := range strings.Split(text, "\n") {
		if j := strings.Index(line, sub); j >= 0 {
			return i, len([]rune(line[:j])) + offset
		}
	}
	t.Fatalf("%q not found", sub)
	return 0, 0
}

func TestDiagnostics(t *testing.T) {
	cl := start(t)
	cl.open("index.md")
	cl.mu.Lock()
	d := cl.diags[cl.uri("index.md")]
	cl.mu.Unlock()
	if len(d) != 1 || d[0].Code != "unresolved" || !strings.Contains(d[0].Message, "Does not exist") {
		t.Fatalf("diagnostics %+v", d)
	}
}

func TestCompletion(t *testing.T) {
	cl := start(t)
	cl.openText("new.md", "see [[kl")
	var res completionList
	cl.call("textDocument/completion", pos("new.md", 0, 8, cl.uri), &res)
	var found *CompletionItem
	for i := range res.Items {
		if res.Items[i].Label == "klupko" {
			found = &res.Items[i]
		}
	}
	if found == nil || found.TextEdit.NewText != "klupko]]" || found.TextEdit.Range.Start.Char != 6 {
		t.Fatalf("klupko item %+v", found)
	}

	cl.openText("new2.md", "see [[Ideas#")
	cl.call("textDocument/completion", pos("new2.md", 0, 12, cl.uri), &res)
	if len(res.Items) != 2 || res.Items[1].Label != "Graph view" {
		t.Fatalf("headings %+v", res.Items)
	}

	cl.openText("new3.md", "x #id")
	cl.call("textDocument/completion", pos("new3.md", 0, 5, cl.uri), &res)
	labels := map[string]bool{}
	for _, it := range res.Items {
		labels[it.Label] = true
	}
	if !labels["idea/graph"] || !labels["moc"] {
		t.Fatalf("tags %v", labels)
	}
}

func TestDefinitionAndReferences(t *testing.T) {
	cl := start(t)
	text := cl.open("index.md")
	line, char := find(t, text, "[[Ideas#Graph view]]", 3)
	var loc Location
	cl.call("textDocument/definition", pos("index.md", line, char, cl.uri), &loc)
	if loc.URI != cl.uri("Ideas.md") || loc.Range.Start.Line != 2 {
		t.Fatalf("definition %+v", loc)
	}

	var refs []Location
	cl.call("textDocument/references", pos("index.md", line, char, cl.uri), &refs)
	if len(refs) != 1 { // only links to that heading
		t.Fatalf("heading refs %+v", refs)
	}
	line, char = find(t, text, "[[Ideas]]", 3)
	cl.call("textDocument/references", pos("index.md", line, char, cl.uri), &refs)
	if len(refs) != 4 {
		t.Fatalf("refs %+v", refs)
	}
}

func TestHover(t *testing.T) {
	cl := start(t)
	text := cl.open("index.md")
	line, char := find(t, text, "[[Ideas#^b1]]", 3)
	var h Hover
	cl.call("textDocument/hover", pos("index.md", line, char, cl.uri), &h)
	if !strings.Contains(h.Contents.Value, "A block worth linking") {
		t.Fatalf("hover %q", h.Contents.Value)
	}
}

func TestRenameNote(t *testing.T) {
	cl := start(t)
	text := cl.open("index.md")
	line, char := find(t, text, "[[Ideas]]", 3)
	var edit struct{ DocumentChanges []json.RawMessage }
	cl.call("textDocument/rename", map[string]any{
		"textDocument": map[string]any{"uri": cl.uri("index.md")},
		"position":     map[string]any{"line": line, "character": char},
		"newName":      "Thoughts",
	}, &edit)
	all := ""
	for _, c := range edit.DocumentChanges {
		all += string(c) + "\n"
	}
	if strings.Count(all, `"newText":"Thoughts"`) != 4 || !strings.Contains(all, `"kind":"rename"`) {
		t.Fatalf("rename edit:\n%s", all)
	}
}

func TestCodeActionCreate(t *testing.T) {
	cl := start(t)
	text := cl.open("index.md")
	line, char := find(t, text, "[[Does not exist]]", 3)
	var actions []CodeAction
	cl.call("textDocument/codeAction", map[string]any{
		"textDocument": map[string]any{"uri": cl.uri("index.md")},
		"range":        map[string]any{"start": map[string]any{"line": line, "character": char}, "end": map[string]any{"line": line, "character": char}},
		"context":      map[string]any{"diagnostics": []any{}},
	}, &actions)
	if len(actions) != 1 || actions[0].Title != "Create note Does not exist.md" {
		t.Fatalf("actions %+v", actions)
	}
}

func TestRelLink(t *testing.T) {
	cases := [][3]string{
		{"index.md", "daily/a b.md", "daily/a%20b.md"},
		{"projects/x.md", "index.md", "../index.md"},
		{"projects/x.md", "projects/y.md", "y.md"},
		{"a/b/c.md", "a/d/e.md", "../d/e.md"},
	}
	for _, c := range cases {
		if got := relLink(c[0], c[1]); got != c[2] {
			t.Errorf("relLink(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}

func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}
