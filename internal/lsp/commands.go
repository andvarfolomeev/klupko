package lsp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/andvarfolomeev/klupko/internal/web"
)

const (
	cmdGraph      = "klupko.graph"      // [uri?] open the graph in a browser, focused on uri
	cmdPreview    = "klupko.preview"    // [uri?] open the markdown preview in a browser, following the editor
	cmdDaily      = "klupko.daily"      // [offsetDays?] open or create a daily note
	cmdCreateNote = "klupko.createNote" // [name] create a note and open it
	cmdReindex    = "klupko.reindex"    // re-read the whole vault from disk
)

func commandNames() []string {
	return []string{cmdGraph, cmdPreview, cmdDaily, cmdCreateNote, cmdReindex}
}

func (s *Server) executeCommand(p *struct {
	Command   string            `json:"command"`
	Arguments []json.RawMessage `json:"arguments"`
}) (any, error) {
	str := func(i int) string {
		var v string
		if i < len(p.Arguments) {
			_ = json.Unmarshal(p.Arguments[i], &v)
		}
		return v
	}
	switch p.Command {
	case cmdGraph:
		return s.openGraph(str(0))
	case cmdPreview:
		return s.openPreview(str(0))
	case cmdDaily:
		var days int
		if len(p.Arguments) > 0 {
			_ = json.Unmarshal(p.Arguments[0], &days)
		}
		return s.daily(days)
	case cmdCreateNote:
		name := str(0)
		if name == "" {
			return nil, errors.New("usage: klupko.createNote <name>")
		}
		rel := s.newNoteRel(name)
		return s.openNote(rel, "# "+path.Base(strings.TrimSuffix(rel, ".md"))+"\n")
	case cmdReindex:
		err := s.vault.Load()
		s.changed("")
		return nil, err
	}
	return nil, &rpcError{Code: codeMethodNotFound, Message: "unknown command " + p.Command}
}

func (s *Server) openGraph(uri string) (any, error) {
	base, err := s.web.Start()
	if err != nil {
		return nil, err
	}
	u := base
	if rel, ok := s.rel(uri); ok {
		s.web.Focus(rel)
		u += "?focus=" + url.QueryEscape(rel)
	}
	s.browse(u, "graph")
	return u, nil
}

func (s *Server) openPreview(uri string) (any, error) {
	base, err := s.web.Start()
	if err != nil {
		return nil, err
	}
	u := base + "preview.html"
	if uri != "" {
		uri = normURI(uri)
		s.web.Cursor(uri, -1)
		u += "?doc=" + url.QueryEscape(uri)
	}
	s.browse(u, "preview")
	return u, nil
}

// browse opens u in a browser, through the editor if it can.
func (s *Server) browse(u, what string) {
	if s.showDocument {
		go func() {
			if err := s.conn.call("window/showDocument", map[string]any{"uri": u, "external": true}, nil); err != nil {
				_ = openBrowser(u)
			}
		}()
	} else if err := openBrowser(u); err != nil {
		s.showMessage(3, "klupko "+what+": "+u)
	}
}

func openBrowser(u string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	return cmd.Start()
}

func (s *Server) daily(offset int) (any, error) {
	s.mu.Lock()
	dir, layout := s.settings.DailyFolder, s.settings.DailyFormat
	s.mu.Unlock()
	name := time.Now().AddDate(0, 0, offset).Format(layout)
	return s.openNote(path.Join(dir, name+".md"), "# "+name+"\n\n")
}

// openNote creates the note on disk if needed and shows it in the editor.
func (s *Server) openNote(rel, initial string) (any, error) {
	abs := s.vault.Abs(rel)
	if _, err := os.Stat(abs); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(abs, []byte(initial), 0o644); err != nil {
			return nil, err
		}
		s.vault.Reload(rel)
		s.changed("")
	}
	if !s.showDocument {
		return nil, fmt.Errorf("created %s, but the editor cannot open documents on request", rel)
	}
	go func() {
		_ = s.conn.call("window/showDocument", map[string]any{"uri": s.uri(rel), "takeFocus": true}, nil)
	}()
	return s.uri(rel), nil
}

func (s *Server) graphSnapshot() web.Snapshot {
	var snap web.Snapshot
	unresolved := map[string]bool{}
	for _, n := range s.vault.Notes() {
		tags := []string{}
		seen := map[string]bool{}
		for _, t := range n.Tags {
			if !seen[t.Name] {
				seen[t.Name] = true
				tags = append(tags, t.Name)
			}
		}
		snap.Nodes = append(snap.Nodes, web.Node{ID: n.Rel, Name: n.Name(), Tags: tags})
		edges := map[string]bool{}
		for _, l := range n.Links {
			if l.Target == "" {
				continue
			}
			to := s.vault.Resolve(n.Rel, l.Target).Rel
			switch {
			case to == "":
				to = "?" + strings.ToLower(l.Target)
				if !unresolved[to] {
					unresolved[to] = true
					snap.Nodes = append(snap.Nodes, web.Node{ID: to, Name: l.Target, Unresolved: true, Tags: []string{}})
				}
			case s.vault.Note(to) == nil:
				continue // attachments are not in the graph
			}
			if to != n.Rel && !edges[to] {
				edges[to] = true
				snap.Edges = append(snap.Edges, web.Edge{Source: n.Rel, Target: to})
			}
		}
	}
	return snap
}
