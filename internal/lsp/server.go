// Package lsp implements the klupko language server.
package lsp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"

	"github.com/andvarfolomeev/klupko/internal/vault"
	"github.com/andvarfolomeev/klupko/internal/web"
)

const Version = "0.1.0"

// Server is a klupko language server bound to one connection.
type Server struct {
	conn  *conn
	vault *vault.Vault
	web   *web.Server

	mu       sync.Mutex
	open     map[string]bool   // Rel of documents open in the editor
	outside  map[string]string // path -> text of markdown documents open in the editor outside the vault
	settings Settings

	resourceOps  map[string]bool
	showDocument bool
	shutdown     bool
}

// Settings come from initializationOptions.
type Settings struct {
	DailyFolder string `json:"dailyFolder"` // where daily notes go, "" for the vault root
	DailyFormat string `json:"dailyFormat"` // Go time layout, default 2006-01-02
	NewNoteDir  string `json:"newNoteFolder"`
}

// Serve runs the server until the client exits.
func Serve(r io.Reader, w io.Writer) error {
	s := &Server{conn: newConn(r, w), open: map[string]bool{}, outside: map[string]string{}}
	defer s.conn.closePending()
	for {
		m, err := s.conn.read()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if s.conn.deliver(m) {
			continue
		}
		if m.ID == nil {
			if m.Method == "exit" {
				if s.web != nil {
					s.web.Close()
				}
				return nil
			}
			s.handleNotification(m.Method, m.Params)
			continue
		}
		// Requests run concurrently so handlers can call back into the client.
		go func(m *message) {
			res, err := s.handleRequest(m.Method, m.Params)
			if err := s.conn.reply(m.ID, res, err); err != nil {
				log.Printf("reply %s: %v", m.Method, err)
			}
		}(m)
	}
}

type handler func(s *Server, params json.RawMessage) (any, error)

func on[P any](f func(*Server, *P) (any, error)) handler {
	return func(s *Server, raw json.RawMessage) (any, error) {
		var p P
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
			}
		}
		return f(s, &p)
	}
}

var requests = map[string]handler{
	"initialize":                     on((*Server).initialize),
	"shutdown":                       func(s *Server, _ json.RawMessage) (any, error) { s.shutdown = true; return nil, nil },
	"textDocument/completion":        on((*Server).completion),
	"textDocument/definition":        on((*Server).definition),
	"textDocument/references":        on((*Server).references),
	"textDocument/hover":             on((*Server).hover),
	"textDocument/documentSymbol":    on((*Server).documentSymbol),
	"textDocument/documentLink":      on((*Server).documentLink),
	"textDocument/documentHighlight": on((*Server).documentHighlight),
	"textDocument/prepareRename":     on((*Server).prepareRename),
	"textDocument/rename":            on((*Server).rename),
	"textDocument/codeAction":        on((*Server).codeAction),
	"workspace/symbol":               on((*Server).workspaceSymbol),
	"workspace/executeCommand":       on((*Server).executeCommand),
	"workspace/willRenameFiles":      on((*Server).willRenameFiles),
}

func (s *Server) handleRequest(method string, params json.RawMessage) (res any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s: panic: %v", method, r)
		}
	}()
	h, ok := requests[method]
	if !ok {
		return nil, &rpcError{Code: codeMethodNotFound, Message: "method not found: " + method}
	}
	if s.vault == nil && method != "initialize" {
		return nil, &rpcError{Code: -32002, Message: "server not initialized"}
	}
	return h(s, params)
}

func (s *Server) handleNotification(method string, raw json.RawMessage) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("%s: panic: %v", method, r)
		}
	}()
	if s.vault == nil {
		return
	}
	switch method {
	case "initialized":
		go s.registerWatchers()
	case "textDocument/didOpen":
		var p DidOpenParams
		if json.Unmarshal(raw, &p) == nil {
			if rel, ok := s.rel(p.TextDocument.URI); ok {
				s.mu.Lock()
				s.open[rel] = true
				s.mu.Unlock()
				s.vault.Set(rel, p.TextDocument.Text)
				s.changed(rel)
			} else {
				s.setOutside(p.TextDocument.URI, p.TextDocument.Text)
			}
			s.web.Cursor(normURI(p.TextDocument.URI), -1)
		}
	case "textDocument/didChange":
		var p DidChangeParams
		if json.Unmarshal(raw, &p) == nil && len(p.ContentChanges) > 0 {
			if rel, ok := s.rel(p.TextDocument.URI); ok {
				s.vault.Set(rel, p.ContentChanges[len(p.ContentChanges)-1].Text)
				s.changed(rel)
			} else {
				s.updateOutside(p.TextDocument.URI, p.ContentChanges[len(p.ContentChanges)-1].Text)
			}
		}
	case "textDocument/didSave":
		var p DidSaveParams
		if json.Unmarshal(raw, &p) == nil && p.Text != nil {
			if rel, ok := s.rel(p.TextDocument.URI); ok {
				s.vault.Set(rel, *p.Text)
				s.changed(rel)
			} else {
				s.updateOutside(p.TextDocument.URI, *p.Text)
			}
		}
	case "textDocument/didClose":
		var p DidCloseParams
		if json.Unmarshal(raw, &p) == nil {
			if rel, ok := s.rel(p.TextDocument.URI); ok {
				s.mu.Lock()
				delete(s.open, rel)
				s.mu.Unlock()
				// The buffer may have been discarded: take the file from disk again.
				s.vault.Reload(rel)
				s.publish(rel)
				s.changed("")
			} else {
				s.closeOutside(p.TextDocument.URI)
			}
		}
	case "workspace/didChangeWatchedFiles":
		var p struct{ Changes []FileEvent }
		if json.Unmarshal(raw, &p) == nil {
			for _, c := range p.Changes {
				rel, ok := s.rel(c.URI)
				if !ok || s.isOpen(rel) {
					continue
				}
				s.vault.Reload(rel)
			}
			s.changed("")
		}
	case "workspace/didRenameFiles":
		var p struct{ Files []FileRename }
		if json.Unmarshal(raw, &p) == nil {
			for _, f := range p.Files {
				if rel, ok := s.rel(f.OldURI); ok {
					s.vault.Remove(rel)
				}
				if rel, ok := s.rel(f.NewURI); ok {
					s.vault.Reload(rel)
				}
			}
			s.changed("")
		}
	case "workspace/didCreateFiles", "workspace/didDeleteFiles":
		var p struct{ Files []struct{ URI string } }
		if json.Unmarshal(raw, &p) == nil {
			for _, f := range p.Files {
				if rel, ok := s.rel(f.URI); ok {
					s.vault.Reload(rel)
				}
			}
			s.changed("")
		}
	}
}

func (s *Server) initialize(p *InitializeParams) (any, error) {
	root := ""
	switch {
	case len(p.WorkspaceFolders) > 0:
		root, _ = uriToPath(p.WorkspaceFolders[0].URI)
	case p.RootURI != "":
		root, _ = uriToPath(p.RootURI)
	case p.RootPath != "":
		root = p.RootPath
	}
	if root == "" {
		root, _ = os.Getwd()
	}
	if len(p.InitializationOptions) > 0 {
		_ = json.Unmarshal(p.InitializationOptions, &s.settings)
	}
	s.resourceOps = map[string]bool{}
	for _, op := range p.Capabilities.Workspace.WorkspaceEdit.ResourceOperations {
		s.resourceOps[op] = true
	}
	s.showDocument = p.Capabilities.Window.ShowDocument.Support
	watch := p.Capabilities.Workspace.DidChangeWatchedFiles.DynamicRegistration

	v := vault.New(root)
	if err := v.Load(); err != nil {
		log.Printf("load %s: %v", root, err)
	}
	s.vault = v
	s.web = web.New(web.Config{
		Graph:   s.graphSnapshot,
		Open:    s.openInEditor,
		Preview: s.preview,
		OpenDoc: s.openDoc,
		File:    s.servedFile,
	})
	s.mu.Lock()
	s.settings.DailyFormat = cmp(s.settings.DailyFormat, "2006-01-02")
	s.mu.Unlock()
	if !watch {
		log.Printf("client cannot watch files: changes made outside the editor are seen only for open documents")
	}

	fileFilter := map[string]any{"filters": []any{map[string]any{"pattern": map[string]any{"glob": "**/*"}}}}
	return map[string]any{
		"serverInfo": map[string]any{"name": "klupko", "version": Version},
		"capabilities": map[string]any{
			"textDocumentSync": map[string]any{
				"openClose": true,
				"change":    1, // full
				"save":      map[string]any{"includeText": true},
			},
			"completionProvider": map[string]any{
				"triggerCharacters": []string{"[", "#", "^", "|"},
			},
			"definitionProvider":        true,
			"referencesProvider":        true,
			"hoverProvider":             true,
			"documentSymbolProvider":    true,
			"workspaceSymbolProvider":   true,
			"documentLinkProvider":      map[string]any{},
			"documentHighlightProvider": true,
			"renameProvider":            map[string]any{"prepareProvider": true},
			"codeActionProvider":        map[string]any{"codeActionKinds": []string{"quickfix", "refactor.extract", "refactor.rewrite"}},
			"executeCommandProvider":    map[string]any{"commands": commandNames()},
			"workspace": map[string]any{
				"workspaceFolders": map[string]any{"supported": true},
				"fileOperations": map[string]any{
					"willRename": fileFilter,
					"didRename":  fileFilter,
					"didCreate":  fileFilter,
					"didDelete":  fileFilter,
				},
			},
		},
	}, nil
}

func cmp(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func (s *Server) registerWatchers() {
	err := s.conn.call("client/registerCapability", map[string]any{
		"registrations": []any{map[string]any{
			"id":     "klupko-watch",
			"method": "workspace/didChangeWatchedFiles",
			"registerOptions": map[string]any{
				"watchers": []any{map[string]any{"globPattern": "**/*"}},
			},
		}},
	}, nil)
	if err != nil {
		log.Printf("register file watcher: %v", err)
	}
}

// rel maps a document URI to a vault path; documents outside the vault are ignored.
func (s *Server) rel(uri string) (string, bool) {
	p, ok := uriToPath(uri)
	if !ok || !isUnder(filepath.Clean(p), s.vault.Root) {
		return "", false
	}
	return s.vault.Rel(p)
}

func (s *Server) uri(rel string) string { return pathToURI(s.vault.Abs(rel)) }

func (s *Server) isOpen(rel string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.open[rel]
}

// changed refreshes diagnostics of open documents and the graph after the index changed.
// focus is the document the user is in, if known.
func (s *Server) changed(focus string) {
	s.mu.Lock()
	open := make([]string, 0, len(s.open))
	for rel := range s.open {
		open = append(open, rel)
	}
	s.mu.Unlock()
	for _, rel := range open {
		s.publish(rel)
	}
	s.web.Changed()
	if focus != "" {
		s.web.Focus(focus)
	}
}

func (s *Server) openInEditor(rel string) {
	if !s.showDocument {
		log.Printf("client does not support window/showDocument")
		return
	}
	go func() {
		err := s.conn.call("window/showDocument", map[string]any{"uri": s.uri(rel), "takeFocus": true}, nil)
		if err != nil {
			log.Printf("showDocument: %v", err)
		}
	}()
}

func (s *Server) showMessage(typ int, msg string) {
	_ = s.conn.notify("window/showMessage", map[string]any{"type": typ, "message": msg})
}
