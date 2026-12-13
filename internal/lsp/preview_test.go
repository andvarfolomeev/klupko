package lsp

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andvarfolomeev/klupko/internal/vault"
	"github.com/andvarfolomeev/klupko/internal/web"
)

func previewServer(t *testing.T) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	copyDir(t, "../../testdata/vault", root)
	root, _ = filepath.EvalSymlinks(root)
	s := &Server{conn: newConn(strings.NewReader(""), io.Discard), open: map[string]bool{}, outside: map[string]string{}}
	s.vault = vault.New(root)
	if err := s.vault.Load(); err != nil {
		t.Fatal(err)
	}
	s.web = web.New(web.Config{})
	t.Cleanup(func() { s.web.Close() })
	return s, root
}

func notify(s *Server, method string, params any) {
	b, _ := json.Marshal(params)
	s.handleNotification(method, b)
}

func TestPreviewVaultNote(t *testing.T) {
	s, root := previewServer(t)
	page, err := s.preview(pathToURI(filepath.Join(root, "index.md")))
	if err != nil {
		t.Fatal(err)
	}
	if page.Title != "Index" || page.Path != "index.md" {
		t.Fatalf("page %q %q", page.Title, page.Path)
	}
	ideas := pathToURI(filepath.Join(root, "Ideas.md"))
	for _, want := range []string{
		`<th>aliases</th><td>Home, Start</td>`,
		`data-doc="` + ideas + `">Ideas</a>`,
		`>the project</a>`,
		`class="wikilink unresolved"`,
		`data-anchor="graph-view">Ideas#Graph view</a>`,
		`data-doc="` + pathToURI(filepath.Join(root, "daily/2026-12-12.md")) + `"`,
		`<img src="file?path=` + strings.ReplaceAll(filepath.Join(root, "attachments"), "/", "%2F") + `%2Fdiagram.png"`,
		`<code>[[not a link]]</code> <span class="tag">#inbox</span>`,
		"<br>", // Obsidian line breaks
	} {
		if !strings.Contains(page.HTML, want) {
			t.Errorf("missing %q in\n%s", want, page.HTML)
		}
	}

	// Unsaved edits are shown.
	notify(s, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": ideas, "text": "# Changed\n"}})
	if page, _ := s.preview(ideas); !strings.Contains(page.HTML, "Changed</h1>") {
		t.Fatalf("edit not shown: %s", page.HTML)
	}

	if _, err := s.preview(pathToURI(filepath.Join(root, "nope.md"))); !errors.Is(err, web.ErrNotFound) {
		t.Fatalf("missing note: %v", err)
	}
}

func TestPreviewOutsideVault(t *testing.T) {
	s, root := previewServer(t)
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	readme := filepath.Join(dir, "README.md")
	for name, data := range map[string]string{"img/a.png": "png", "docs/more.md": "# More\n", "secret.txt": "no"} {
		p := filepath.Join(dir, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	uri := pathToURI(readme)
	if _, err := s.preview(uri); !errors.Is(err, web.ErrNotFound) {
		t.Fatalf("not open yet: %v", err)
	}

	notify(s, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{
		"uri": uri, "text": "# Readme\nline one\nline two\n\n![a](img/a.png) [more](docs/more.md) [[Ideas]]\n\n```mermaid\ngraph TD; A-->B\n```\n",
	}})
	page, err := s.preview(uri)
	if err != nil {
		t.Fatal(err)
	}
	if page.Title != "Readme" || !strings.HasSuffix(page.Path, "README.md") {
		t.Fatalf("page %q %q", page.Title, page.Path)
	}
	for _, want := range []string{
		"line one\nline two", // plain markdown: soft breaks
		`src="file?path=` + strings.ReplaceAll(filepath.Join(dir, "img"), "/", "%2F") + `%2Fa.png"`,
		`data-doc="` + pathToURI(filepath.Join(dir, "docs/more.md")) + `"`,
		`<span class="wikilink unresolved"`, // no vault for this document
		`<pre class="mermaid" data-line="6">`,
	} {
		if !strings.Contains(page.HTML, want) {
			t.Errorf("missing %q in\n%s", want, page.HTML)
		}
	}

	// Linked markdown next to the document can be followed; other files cannot be read.
	if p, err := s.preview(pathToURI(filepath.Join(dir, "docs/more.md"))); err != nil || p.Title != "More" {
		t.Fatalf("linked doc: %v %+v", err, p)
	}
	if _, ok := s.servedFile(filepath.Join(dir, "img/a.png")); !ok {
		t.Fatal("image next to the document refused")
	}
	if _, ok := s.servedFile(filepath.Join(root, "attachments/diagram.png")); !ok {
		t.Fatal("vault image refused")
	}
	for _, p := range []string{filepath.Join(dir, "secret.txt"), "/etc/hosts", "img/a.png", filepath.Join(dir, "../x.png")} {
		if _, ok := s.servedFile(p); ok {
			t.Errorf("served %s", p)
		}
	}

	notify(s, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": uri}, "contentChanges": []any{map[string]any{"text": "# New title\n"}}})
	if p, _ := s.preview(uri); p.Title != "New title" {
		t.Fatalf("change not seen: %+v", p)
	}
	notify(s, "textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": uri}})
	if _, err := s.preview(uri); !errors.Is(err, web.ErrNotFound) {
		t.Fatalf("closed doc: %v", err)
	}
	if _, ok := s.servedFile(filepath.Join(dir, "img/a.png")); ok {
		t.Fatal("image served after the document was closed")
	}
}
