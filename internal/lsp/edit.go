package lsp

import (
	"errors"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/andvarfolomeev/klupko/internal/vault"
)

type renameParams struct {
	TextDocumentPositionParams
	NewName string `json:"newName"`
}

func (s *Server) prepareRename(p *TextDocumentPositionParams) (any, error) {
	c, ok := s.at(*p)
	if !ok {
		return nil, nil
	}
	switch {
	case c.link != nil && c.link.Heading != "" && c.link.HeadingRange.Contains(p.Position):
		if t := s.resolve(c.note.Rel, c.link); t.note != nil && t.found {
			return map[string]any{"range": c.link.HeadingRange, "placeholder": c.link.Heading}, nil
		}
	case c.link != nil:
		if t := s.resolve(c.note.Rel, c.link); t.note != nil && c.link.Target != "" {
			return map[string]any{"range": c.link.TargetRange, "placeholder": t.note.Name()}, nil
		}
	case c.head != nil:
		return map[string]any{"range": headingTextRange(c.note, *c.head), "placeholder": c.head.Text}, nil
	}
	return nil, &rpcError{Code: -32602, Message: "Rename works on [[links]] (renames the note) and headings"}
}

func (s *Server) rename(p *renameParams) (any, error) {
	c, ok := s.at(p.TextDocumentPositionParams)
	if !ok {
		return nil, nil
	}
	name := strings.TrimSpace(p.NewName)
	if name == "" {
		return nil, errors.New("empty name")
	}
	switch {
	case c.link != nil && c.link.Heading != "" && c.link.HeadingRange.Contains(p.Position):
		t := s.resolve(c.note.Rel, c.link)
		h, ok := t.note.FindHeading(c.link.Heading)
		if !ok {
			return nil, errors.New("heading not found")
		}
		return s.renameHeading(t.note, h, name), nil
	case c.link != nil:
		t := s.resolve(c.note.Rel, c.link)
		if t.note == nil {
			return nil, errors.New("link does not point to a note")
		}
		return s.renameNote(t.rel, name)
	case c.head != nil:
		return s.renameHeading(c.note, *c.head, name), nil
	}
	return nil, nil
}

// renameNote renames a note and rewrites every link to it.
func (s *Server) renameNote(rel, name string) (*WorkspaceEdit, error) {
	if !s.resourceOps["rename"] {
		return nil, errors.New("the editor cannot rename files through LSP; rename the file in the editor's file explorer and links will be updated")
	}
	ext := path.Ext(rel)
	name = strings.TrimSuffix(name, ext)
	newRel := path.Join(path.Dir(rel), name) + ext
	if strings.Contains(name, "/") {
		newRel = strings.TrimPrefix(path.Clean(name), "/") + ext
	}
	if newRel == rel {
		return &WorkspaceEdit{DocumentChanges: []any{}}, nil
	}
	if s.vault.Note(newRel) != nil {
		return nil, errors.New(newRel + " already exists")
	}
	edits := s.linkEdits(map[string]string{rel: newRel})
	edits = append(edits, RenameFile{Kind: "rename", OldURI: s.uri(rel), NewURI: s.uri(newRel)})
	return &WorkspaceEdit{DocumentChanges: edits}, nil
}

// willRenameFiles rewrites links before the editor renames files or folders.
func (s *Server) willRenameFiles(p *struct{ Files []FileRename }) (any, error) {
	renames := map[string]string{}
	for _, f := range p.Files {
		oldRel, ok1 := s.rel(f.OldURI)
		newRel, ok2 := s.rel(f.NewURI)
		if !ok1 || !ok2 {
			continue
		}
		if s.vault.Note(oldRel) != nil {
			renames[oldRel] = newRel
			continue
		}
		// A folder: everything under it moves.
		for _, n := range s.vault.Notes() {
			if strings.HasPrefix(n.Rel, oldRel+"/") {
				renames[n.Rel] = newRel + strings.TrimPrefix(n.Rel, oldRel)
			}
		}
		for _, f := range s.vault.Files() {
			if f == oldRel || strings.HasPrefix(f, oldRel+"/") {
				renames[f] = newRel + strings.TrimPrefix(f, oldRel)
			}
		}
	}
	if len(renames) == 0 {
		return nil, nil
	}
	return &WorkspaceEdit{DocumentChanges: s.linkEdits(renames)}, nil
}

// linkEdits returns text edits that keep links pointing at renamed notes and files.
func (s *Server) linkEdits(renames map[string]string) []any {
	// Paths as they will be after the rename, to pick the shortest unique link text.
	var after []string
	for _, n := range s.vault.Notes() {
		after = append(after, renamed(n.Rel, renames))
	}
	for _, f := range s.vault.Files() {
		after = append(after, renamed(f, renames))
	}

	byURI := map[string][]TextEdit{}
	for _, n := range s.vault.Notes() {
		for _, l := range n.Links {
			if l.Target == "" {
				continue
			}
			old := s.vault.Resolve(n.Rel, l.Target).Rel
			newRel, ok := renames[old]
			if !ok {
				continue
			}
			var text string
			if l.Wiki {
				text = shortestLink(newRel, after, strings.HasSuffix(strings.ToLower(l.Target), ".md"))
				// Keep the author's spelling when the link still names the same file.
				if strings.EqualFold(text, l.Target) {
					continue
				}
			} else {
				text = relLink(renamed(n.Rel, renames), newRel)
			}
			uri := s.uri(n.Rel)
			byURI[uri] = append(byURI[uri], TextEdit{Range: l.TargetRange, NewText: text})
		}
	}
	return groupEdits(byURI)
}

func groupEdits(byURI map[string][]TextEdit) []any {
	uris := make([]string, 0, len(byURI))
	for u := range byURI {
		uris = append(uris, u)
	}
	sort.Strings(uris)
	out := make([]any, 0, len(uris))
	for _, u := range uris {
		out = append(out, docEdit(u, byURI[u]))
	}
	return out
}

func renamed(rel string, renames map[string]string) string {
	if n, ok := renames[rel]; ok {
		return n
	}
	return rel
}

// shortestLink is the shortest path suffix of rel that names exactly one of all.
func shortestLink(rel string, all []string, withExt bool) string {
	name := rel
	if vault.IsNote(rel) && !withExt {
		name = strings.TrimSuffix(rel, path.Ext(rel))
	}
	parts := strings.Split(name, "/")
	for i := len(parts) - 1; i > 0; i-- {
		suffix := strings.ToLower(strings.Join(parts[i:], "/"))
		count := 0
		for _, o := range all {
			lo := strings.ToLower(o)
			for _, form := range []string{lo, strings.TrimSuffix(lo, path.Ext(lo))} {
				if form == suffix || strings.HasSuffix(form, "/"+suffix) {
					count++
					break
				}
			}
		}
		if count == 1 {
			return strings.Join(parts[i:], "/")
		}
	}
	return name
}

// relLink is the markdown link from a note to rel.
func relLink(from, rel string) string {
	fromParts := strings.Split(path.Dir(from), "/")
	if path.Dir(from) == "." {
		fromParts = nil
	}
	toParts := strings.Split(rel, "/")
	i := 0
	for i < len(fromParts) && i < len(toParts)-1 && fromParts[i] == toParts[i] {
		i++
	}
	out := strings.Repeat("../", len(fromParts)-i) + strings.Join(toParts[i:], "/")
	return strings.ReplaceAll(out, " ", "%20")
}

func headingTextRange(n *vault.Note, h vault.Heading) Range {
	line := vault.Line(n.Text, h.Range.Start.Line)
	i := strings.Index(line, h.Text)
	if i < 0 {
		return h.Range
	}
	return Range{
		Start: Position{Line: h.Range.Start.Line, Char: vault.UTF16Len(line[:i])},
		End:   Position{Line: h.Range.Start.Line, Char: vault.UTF16Len(line[:i+len(h.Text)])},
	}
}

func (s *Server) renameHeading(n *vault.Note, h vault.Heading, name string) *WorkspaceEdit {
	byURI := map[string][]TextEdit{
		s.uri(n.Rel): {{Range: headingTextRange(n, h), NewText: name}},
	}
	norm := func(x string) string { return strings.ToLower(strings.Join(strings.Fields(x), " ")) }
	for _, src := range s.vault.Notes() {
		for _, l := range src.Links {
			if l.Heading == "" || norm(l.Heading) != norm(h.Text) {
				continue
			}
			if s.vault.Resolve(src.Rel, l.Target).Rel != n.Rel {
				continue
			}
			text := name
			if !l.Wiki {
				text = strings.ReplaceAll(name, " ", "%20")
			}
			uri := s.uri(src.Rel)
			byURI[uri] = append(byURI[uri], TextEdit{Range: l.HeadingRange, NewText: text})
		}
	}
	return &WorkspaceEdit{DocumentChanges: groupEdits(byURI)}
}

type codeActionParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Range        Range                  `json:"range"`
	Context      struct {
		Diagnostics []Diagnostic `json:"diagnostics"`
	} `json:"context"`
}

func (s *Server) codeAction(p *codeActionParams) (any, error) {
	rel, ok := s.rel(p.TextDocument.URI)
	n := s.vault.Note(rel)
	actions := []CodeAction{}
	if !ok || n == nil {
		return actions, nil
	}
	s.graph.Focus(rel)

	overlaps := func(r Range) bool {
		return r.Contains(p.Range.Start) || r.Contains(p.Range.End) || p.Range.Contains(r.Start)
	}
	seen := map[string]bool{}
	for i := range n.Links {
		l := &n.Links[i]
		if !overlaps(l.Range) {
			continue
		}
		t := s.resolve(rel, l)
		switch {
		case t.rel == "" && l.Target != "" && !seen[strings.ToLower(l.Target)]:
			seen[strings.ToLower(l.Target)] = true
			actions = append(actions, s.createNoteAction(l.Target, p.Context.Diagnostics))
		case t.note != nil && l.Wiki && !l.Embed:
			actions = append(actions, CodeAction{
				Title: "Convert to markdown link",
				Kind:  "refactor.rewrite",
				Edit:  s.replaceLink(rel, l, toMarkdownLink(rel, t.rel, l, t.note)),
			})
		case t.note != nil && !l.Wiki && !l.Embed:
			actions = append(actions, CodeAction{
				Title: "Convert to [[wikilink]]",
				Kind:  "refactor.rewrite",
				Edit:  s.replaceLink(rel, l, s.toWikiLink(t.rel, l, t.note)),
			})
		}
	}
	if p.Range.Start != p.Range.End && s.resourceOps["create"] {
		if a, ok := s.extractAction(n, p.Range); ok {
			actions = append(actions, a)
		}
	}
	return actions, nil
}

func (s *Server) replaceLink(rel string, l *vault.Link, text string) *WorkspaceEdit {
	return &WorkspaceEdit{DocumentChanges: []any{docEdit(s.uri(rel), []TextEdit{{Range: l.Range, NewText: text}})}}
}

func toMarkdownLink(from, rel string, l *vault.Link, n *vault.Note) string {
	text := l.Alias
	if text == "" {
		text = n.Name()
		if l.Heading != "" {
			text += " › " + l.Heading
		}
	}
	dest := relLink(from, rel)
	if l.Heading != "" {
		dest += "#" + strings.ReplaceAll(l.Heading, " ", "%20")
	} else if l.Block != "" {
		dest += "#^" + l.Block
	}
	return "[" + text + "](" + dest + ")"
}

func (s *Server) toWikiLink(rel string, l *vault.Link, n *vault.Note) string {
	inner := s.vault.LinkText(rel)
	if l.Heading != "" {
		inner += "#" + l.Heading
	} else if l.Block != "" {
		inner += "#^" + l.Block
	}
	if l.Alias != "" && l.Alias != n.Name() {
		inner += "|" + l.Alias
	}
	return "[[" + inner + "]]"
}

// newNoteRel is where a note for an unresolved [[target]] is created.
func (s *Server) newNoteRel(target string) string {
	target = strings.TrimSuffix(strings.TrimPrefix(path.Clean(target), "/"), ".md") + ".md"
	if strings.Contains(target, "/") {
		return target
	}
	s.mu.Lock()
	dir := s.settings.NewNoteDir
	s.mu.Unlock()
	return path.Join(dir, target)
}

func (s *Server) createNoteAction(target string, diags []Diagnostic) CodeAction {
	rel := s.newNoteRel(target)
	var related []Diagnostic
	for _, d := range diags {
		if d.Code == "unresolved" {
			related = append(related, d)
		}
	}
	a := CodeAction{Title: "Create note " + rel, Kind: "quickfix", IsPreferred: true, Diagnostics: related}
	if s.resourceOps["create"] {
		a.Edit = &WorkspaceEdit{DocumentChanges: s.createFileEdits(rel, "# "+path.Base(target)+"\n")}
	} else {
		a.Command = &Command{Title: a.Title, Command: cmdCreateNote, Arguments: []any{target}}
	}
	return a
}

func (s *Server) createFileEdits(rel, text string) []any {
	c := CreateFile{Kind: "create", URI: s.uri(rel)}
	c.Options.IgnoreIfExists = true
	return []any{c, docEdit(s.uri(rel), []TextEdit{{NewText: text}})}
}

var unsafeName = regexp.MustCompile(`[\\/:*?"<>|#^\[\]]+`)

// noteNameFrom derives a file name from the first line of a text.
func noteNameFrom(text string) string {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#>-*+ "))
		if line == "" {
			continue
		}
		name := strings.TrimSpace(unsafeName.ReplaceAllString(line, " "))
		name = strings.Join(strings.Fields(name), " ")
		if r := []rune(name); len(r) > 60 {
			name = strings.TrimSpace(string(r[:60]))
		}
		if name != "" {
			return name
		}
	}
	return "Untitled"
}

func (s *Server) extractAction(n *vault.Note, r Range) (CodeAction, bool) {
	text := textInRange(n.Text, r)
	if strings.TrimSpace(text) == "" {
		return CodeAction{}, false
	}
	name := noteNameFrom(text)
	rel := s.newNoteRel(name)
	for i := 2; s.vault.Note(rel) != nil; i++ {
		rel = s.newNoteRel(name + " " + strconv.Itoa(i))
	}
	body := text
	if !strings.HasPrefix(strings.TrimSpace(text), "#") {
		body = "# " + name + "\n\n" + text
	}
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	changes := s.createFileEdits(rel, body)
	changes = append(changes, docEdit(s.uri(n.Rel), []TextEdit{{Range: r, NewText: "[[" + strings.TrimSuffix(path.Base(rel), ".md") + "]]"}}))
	return CodeAction{Title: "Extract to new note " + rel, Kind: "refactor.extract", Edit: &WorkspaceEdit{DocumentChanges: changes}}, true
}

func textInRange(text string, r Range) string {
	lines := strings.Split(text, "\n")
	off := func(p Position) int {
		if p.Line >= len(lines) {
			return len(text)
		}
		o := 0
		for _, l := range lines[:p.Line] {
			o += len(l) + 1
		}
		return o + vault.ByteOffset(lines[p.Line], p.Char)
	}
	a, b := off(r.Start), off(r.End)
	if a > b {
		return ""
	}
	return text[a:b]
}
