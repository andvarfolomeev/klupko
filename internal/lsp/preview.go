package lsp

import (
	"errors"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/andvarfolomeev/klupko/internal/render"
	"github.com/andvarfolomeev/klupko/internal/vault"
	"github.com/andvarfolomeev/klupko/internal/web"
)

// The preview renders vault notes and also markdown documents open in the editor
// outside the vault. For those there are no [[wikilinks]]; relative links and
// images are taken from the document's folder.

// normURI rewrites a file URI the way the server writes it, so URIs from the
// editor and from the preview compare equal.
func normURI(uri string) string {
	if p, ok := uriToPath(uri); ok {
		return pathToURI(filepath.Clean(p))
	}
	return uri
}

func (s *Server) setOutside(uri, text string) {
	p, ok := uriToPath(uri)
	if !ok || !vault.IsNote(p) {
		return
	}
	s.mu.Lock()
	s.outside[filepath.Clean(p)] = text
	s.mu.Unlock()
	s.web.Changed()
}

func (s *Server) updateOutside(uri, text string) {
	p, ok := uriToPath(uri)
	if !ok {
		return
	}
	p = filepath.Clean(p)
	s.mu.Lock()
	_, known := s.outside[p]
	if known {
		s.outside[p] = text
	}
	s.mu.Unlock()
	if known {
		s.web.Changed()
	}
}

func (s *Server) closeOutside(uri string) {
	if p, ok := uriToPath(uri); ok {
		s.mu.Lock()
		delete(s.outside, filepath.Clean(p))
		s.mu.Unlock()
	}
}

// nearOutside reports whether p lies in the folder (or below) of a document
// open outside the vault: the files such a document may link to.
func (s *Server) nearOutside(p string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for doc := range s.outside {
		if isUnder(p, filepath.Dir(doc)) {
			return true
		}
	}
	return false
}

// docText returns the text of a document the preview may show, and its vault
// path if it is a note.
func (s *Server) docText(uri string) (text, rel string, ok bool) {
	if rel, ok := s.rel(uri); ok {
		if n := s.vault.Note(rel); n != nil {
			return n.Text, rel, true
		}
	}
	p, ok := uriToPath(uri)
	if !ok {
		return "", "", false
	}
	p = filepath.Clean(p)
	s.mu.Lock()
	text, open := s.outside[p]
	s.mu.Unlock()
	if open {
		return text, "", true
	}
	// A markdown file next to an open document, followed from a link.
	if vault.IsNote(p) && !isUnder(p, s.vault.Root) && s.nearOutside(p) {
		if b, err := os.ReadFile(p); err == nil {
			return string(b), "", true
		}
	}
	return "", "", false
}

func (s *Server) preview(uri string) (web.Page, error) {
	uri = normURI(uri)
	text, rel, ok := s.docText(uri)
	if !ok {
		return web.Page{}, web.ErrNotFound
	}
	page := web.Page{Doc: uri}
	if rel != "" {
		page.Path = rel
		page.Title = vault.Parse(rel, text).Title()
	} else {
		p, _ := uriToPath(uri)
		page.Path = p
		if home, err := os.UserHomeDir(); err == nil && isUnder(p, home) {
			page.Path = "~" + strings.TrimPrefix(p, home)
		}
		page.Title = vault.Parse(filepath.Base(p), text).Title()
	}
	// Obsidian breaks lines where the note does; plain markdown does not.
	page.HTML = render.Render(uri, text, resolver{s}, render.Options{HardWraps: rel != ""})
	return page, nil
}

// fileURL is where the browser loads a local file from.
func fileURL(abs string) string { return "file?path=" + url.QueryEscape(abs) }

// servedFile decides whether the preview may load a local file: media files in
// the vault or next to a document open outside it.
func (s *Server) servedFile(p string) (string, bool) {
	if p == "" || !filepath.IsAbs(p) {
		return "", false
	}
	p = filepath.Clean(p)
	switch strings.ToLower(path.Ext(filepath.ToSlash(p))) {
	case ".png", ".jpg", ".jpeg", ".gif", ".svg", ".webp", ".bmp", ".avif",
		".mp3", ".wav", ".ogg", ".m4a", ".flac", ".mp4", ".webm", ".mov", ".mkv", ".ogv", ".pdf":
	default:
		return "", false
	}
	if isUnder(p, s.vault.Root) || s.nearOutside(p) {
		return p, true
	}
	return "", false
}

// openDoc shows a document from a preview link in the editor.
func (s *Server) openDoc(uri string) error {
	uri = normURI(uri)
	if rel, ok := s.rel(uri); ok && s.vault.Note(rel) != nil {
		s.openInEditor(rel)
		return nil
	}
	if _, _, ok := s.docText(uri); !ok {
		return web.ErrNotFound
	}
	if !s.showDocument {
		return errors.New("the editor cannot open documents on request")
	}
	go func() {
		_ = s.conn.call("window/showDocument", map[string]any{"uri": uri, "takeFocus": true}, nil)
	}()
	return nil
}

// resolver resolves links for the renderer.
type resolver struct{ s *Server }

func (r resolver) Text(doc string) (string, bool) {
	text, _, ok := r.s.docText(doc)
	return text, ok
}

func (r resolver) Resolve(doc, target string, wiki bool) (render.Ref, bool) {
	s := r.s
	if rel, ok := s.rel(doc); ok && s.vault.Note(rel) != nil {
		if res := s.vault.Resolve(rel, target); res.Rel != "" {
			if s.vault.Note(res.Rel) != nil {
				return render.Ref{Doc: s.uri(res.Rel)}, true
			}
			return render.Ref{URL: fileURL(s.vault.Abs(res.Rel))}, true
		}
	}
	if wiki {
		return render.Ref{}, false
	}
	// A path relative to the document.
	from, ok := uriToPath(doc)
	if !ok {
		return render.Ref{}, false
	}
	p := filepath.FromSlash(target)
	if !filepath.IsAbs(p) {
		p = filepath.Join(filepath.Dir(from), p)
	}
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return render.Ref{}, false
	}
	if vault.IsNote(p) {
		return render.Ref{Doc: pathToURI(p)}, true
	}
	return render.Ref{URL: fileURL(p)}, true
}
