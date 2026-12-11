package lsp

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/andvarfolomeev/klupko/internal/vault"
)

// at returns the note of a document and what is under the cursor.
type cursor struct {
	note *vault.Note
	link *vault.Link
	tag  *vault.Tag
	head *vault.Heading
}

func (s *Server) at(p TextDocumentPositionParams) (cursor, bool) {
	rel, ok := s.rel(p.TextDocument.URI)
	if !ok {
		return cursor{}, false
	}
	n := s.vault.Note(rel)
	if n == nil {
		return cursor{}, false
	}
	c := cursor{note: n}
	for i := range n.Links {
		if n.Links[i].Range.Contains(p.Position) {
			c.link = &n.Links[i]
		}
	}
	for i := range n.Tags {
		if t := &n.Tags[i]; t.Range != (Range{}) && t.Range.Contains(p.Position) {
			c.tag = t
		}
	}
	for i := range n.Headings {
		if h := &n.Headings[i]; h.Range.Start.Line == p.Position.Line {
			c.head = h
		}
	}
	return c, true
}

// target is where a link points: a note or attachment and, optionally, a place in it.
type target struct {
	rel   string
	note  *vault.Note // nil for attachments
	rng   Range
	found bool // heading or block found (true when the link has none)
	res   vault.Resolution
}

func (s *Server) resolve(from string, l *vault.Link) target {
	res := s.vault.Resolve(from, l.Target)
	t := target{rel: res.Rel, res: res, found: true}
	if res.Rel == "" {
		return t
	}
	t.note = s.vault.Note(res.Rel)
	if t.note == nil {
		return t
	}
	switch {
	case l.Block != "":
		b, ok := t.note.FindBlock(l.Block)
		t.rng, t.found = b.Range, ok
	case l.Heading != "":
		h, ok := t.note.FindHeading(l.Heading)
		t.rng, t.found = h.Range, ok
	}
	return t
}

func (s *Server) definition(p *TextDocumentPositionParams) (any, error) {
	c, ok := s.at(*p)
	if !ok || c.link == nil {
		return nil, nil
	}
	t := s.resolve(c.note.Rel, c.link)
	if t.rel == "" {
		return nil, nil
	}
	return Location{URI: s.uri(t.rel), Range: Range{Start: t.rng.Start, End: t.rng.Start}}, nil
}

func (s *Server) references(p *TextDocumentPositionParams) (any, error) {
	c, ok := s.at(*p)
	if !ok {
		return nil, nil
	}
	if c.tag != nil {
		return s.tagLocations(c.tag.Name), nil
	}
	rel := c.note.Rel
	if c.link != nil {
		if rel = s.resolve(c.note.Rel, c.link).rel; rel == "" {
			return s.unresolvedLocations(c.link.Target), nil
		}
	}
	var heading string
	switch {
	case c.link != nil:
		heading = c.link.Heading
	case c.head != nil:
		heading = c.head.Text
	}
	out := []Location{}
	for _, b := range s.vault.Backlinks(rel) {
		if heading != "" && !strings.EqualFold(strings.Join(strings.Fields(b.Link.Heading), " "), strings.Join(strings.Fields(heading), " ")) {
			continue
		}
		out = append(out, Location{URI: s.uri(b.From), Range: b.Link.Range})
	}
	return out, nil
}

func (s *Server) tagLocations(name string) []Location {
	out := []Location{}
	for _, n := range s.vault.Notes() {
		for _, t := range n.Tags {
			if strings.EqualFold(t.Name, name) || strings.HasPrefix(strings.ToLower(t.Name), strings.ToLower(name)+"/") {
				out = append(out, Location{URI: s.uri(n.Rel), Range: t.Range})
			}
		}
	}
	return out
}

func (s *Server) unresolvedLocations(target string) []Location {
	out := []Location{}
	for _, n := range s.vault.Notes() {
		for _, l := range n.Links {
			if strings.EqualFold(l.Target, target) && s.vault.Resolve(n.Rel, l.Target).Rel == "" {
				out = append(out, Location{URI: s.uri(n.Rel), Range: l.Range})
			}
		}
	}
	return out
}

func (s *Server) hover(p *TextDocumentPositionParams) (any, error) {
	c, ok := s.at(*p)
	if !ok {
		return nil, nil
	}
	s.graph.Focus(c.note.Rel)
	switch {
	case c.link != nil:
		t := s.resolve(c.note.Rel, c.link)
		var md string
		switch {
		case t.rel == "":
			md = fmt.Sprintf("**%s** does not exist yet", c.link.Target)
		case t.note == nil:
			md = fmt.Sprintf("**%s**", t.rel)
			if isImage(t.rel) {
				md += fmt.Sprintf("\n\n![](%s)", s.uri(t.rel))
			}
		case !t.found:
			md = fmt.Sprintf("**%s**: no %s", t.rel, missingWhat(c.link))
		default:
			md = fmt.Sprintf("**%s**\n\n---\n\n%s", t.rel, excerpt(t.note, c.link))
		}
		if len(t.res.Ambiguous) > 1 {
			md += "\n\n---\n\nAmbiguous, also: " + strings.Join(t.res.Ambiguous[1:], ", ")
		}
		return Hover{Contents: Markup{Kind: "markdown", Value: md}, Range: &c.link.Range}, nil
	case c.tag != nil:
		notes := s.vault.Tags()[c.tag.Name]
		md := fmt.Sprintf("**#%s** · %d notes\n\n", c.tag.Name, len(notes))
		for i, rel := range notes {
			if i == 20 {
				md += fmt.Sprintf("- … %d more\n", len(notes)-i)
				break
			}
			md += "- " + rel + "\n"
		}
		return Hover{Contents: Markup{Kind: "markdown", Value: md}, Range: &c.tag.Range}, nil
	}
	return nil, nil
}

func missingWhat(l *vault.Link) string {
	if l.Block != "" {
		return "block ^" + l.Block
	}
	return "heading \"" + l.Heading + "\""
}

func isImage(rel string) bool {
	switch strings.ToLower(path.Ext(rel)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".svg", ".webp", ".bmp":
		return true
	}
	return false
}

const excerptLines = 30

// excerpt returns the part of a note a link points to, for previews.
func excerpt(n *vault.Note, l *vault.Link) string {
	lines := strings.Split(n.Text, "\n")
	from, to := 0, len(lines)
	switch {
	case l.Block != "":
		if b, ok := n.FindBlock(l.Block); ok {
			from, to = b.Range.Start.Line, b.Range.Start.Line+1
			// A block id on its own line marks the paragraph above.
			if strings.TrimSpace(lines[from]) == "^"+b.ID {
				for from > 0 && strings.TrimSpace(lines[from-1]) != "" {
					from--
				}
			}
		}
	case l.Heading != "":
		if h, ok := n.FindHeading(l.Heading); ok {
			from = h.Range.Start.Line
			for _, o := range n.Headings {
				if o.Range.Start.Line > from && o.Level <= h.Level {
					to = o.Range.Start.Line
					break
				}
			}
		}
	default:
		if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
			for i := 1; i < len(lines); i++ {
				if t := strings.TrimSpace(lines[i]); t == "---" || t == "..." {
					from = i + 1
					break
				}
			}
		}
	}
	if to-from > excerptLines {
		to = from + excerptLines
	}
	out := strings.TrimSpace(strings.Join(lines[from:to], "\n"))
	if to < len(lines) && l.Block == "" {
		out += "\n\n…"
	}
	return out
}

func (s *Server) documentSymbol(p *struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
}) (any, error) {
	rel, ok := s.rel(p.TextDocument.URI)
	n := s.vault.Note(rel)
	if !ok || n == nil {
		return []DocumentSymbol{}, nil
	}
	end := Position{Line: n.Lines}
	type frame struct {
		level int
		sym   *DocumentSymbol
	}
	root := &DocumentSymbol{}
	stack := []frame{{0, root}}
	for i, h := range n.Headings {
		// A section ends where the next heading of the same or higher level starts.
		secEnd := end
		for _, o := range n.Headings[i+1:] {
			if o.Level <= h.Level {
				secEnd = o.Range.Start
				break
			}
		}
		for len(stack) > 1 && stack[len(stack)-1].level >= h.Level {
			stack = stack[:len(stack)-1]
		}
		parent := stack[len(stack)-1].sym
		parent.Children = append(parent.Children, DocumentSymbol{
			Name:           h.Text,
			Detail:         strings.Repeat("#", h.Level),
			Kind:           symbolString,
			Range:          Range{Start: h.Range.Start, End: secEnd},
			SelectionRange: h.Range,
		})
		stack = append(stack, frame{h.Level, &parent.Children[len(parent.Children)-1]})
	}
	if root.Children == nil {
		return []DocumentSymbol{}, nil
	}
	return root.Children, nil
}

func (s *Server) workspaceSymbol(p *struct {
	Query string `json:"query"`
}) (any, error) {
	q := strings.ToLower(p.Query)
	match := func(text string) bool { return fuzzy(strings.ToLower(text), q) }
	out := []SymbolInformation{}
	for _, n := range s.vault.Notes() {
		loc := Location{URI: s.uri(n.Rel)}
		if match(n.Name()) {
			out = append(out, SymbolInformation{Name: n.Name(), Kind: symbolFile, Location: loc, ContainerName: path.Dir(n.Rel)})
		}
		for _, a := range n.Aliases {
			if match(a) {
				out = append(out, SymbolInformation{Name: a, Kind: symbolFile, Location: loc, ContainerName: n.Rel})
			}
		}
		for _, h := range n.Headings {
			if match(h.Text) {
				out = append(out, SymbolInformation{Name: h.Text, Kind: symbolString, Location: Location{URI: loc.URI, Range: h.Range}, ContainerName: n.Name()})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	if len(out) > 500 {
		out = out[:500]
	}
	return out, nil
}

// fuzzy reports whether all runes of q appear in s in order.
func fuzzy(s, q string) bool {
	for _, r := range q {
		i := strings.IndexRune(s, r)
		if i < 0 {
			return false
		}
		s = s[i+len(string(r)):]
	}
	return true
}

func (s *Server) documentLink(p *struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
}) (any, error) {
	rel, ok := s.rel(p.TextDocument.URI)
	n := s.vault.Note(rel)
	out := []DocumentLink{}
	if !ok || n == nil {
		return out, nil
	}
	for i := range n.Links {
		l := &n.Links[i]
		t := s.resolve(rel, l)
		if t.rel == "" {
			continue
		}
		u := s.uri(t.rel)
		if t.rng != (Range{}) {
			u += fmt.Sprintf("#L%d", t.rng.Start.Line+1)
		}
		out = append(out, DocumentLink{Range: l.Range, Target: u, Tooltip: t.rel})
	}
	return out, nil
}

func (s *Server) documentHighlight(p *TextDocumentPositionParams) (any, error) {
	c, ok := s.at(*p)
	out := []DocumentHighlight{}
	if !ok {
		return out, nil
	}
	s.graph.Focus(c.note.Rel)
	switch {
	case c.link != nil:
		want := s.vault.Resolve(c.note.Rel, c.link.Target).Rel
		for _, l := range c.note.Links {
			r := s.vault.Resolve(c.note.Rel, l.Target).Rel
			if r == want && (r != "" || strings.EqualFold(l.Target, c.link.Target)) {
				out = append(out, DocumentHighlight{Range: l.Range, Kind: 1})
			}
		}
	case c.tag != nil:
		for _, t := range c.note.Tags {
			if strings.EqualFold(t.Name, c.tag.Name) && t.Range != (Range{}) {
				out = append(out, DocumentHighlight{Range: t.Range, Kind: 1})
			}
		}
	}
	return out, nil
}

// publish sends diagnostics for a note: broken, ambiguous and dangling links.
func (s *Server) publish(rel string) {
	n := s.vault.Note(rel)
	diags := []Diagnostic{}
	if n != nil {
		for i := range n.Links {
			l := &n.Links[i]
			t := s.resolve(rel, l)
			d := Diagnostic{Range: l.Range, Source: "klupko"}
			switch {
			case t.rel == "":
				d.Severity, d.Code = 2, "unresolved"
				d.Message = fmt.Sprintf("Note %q does not exist", l.Target)
				d.Data = map[string]string{"target": l.Target}
			case !t.found:
				d.Severity, d.Code = 2, "missing-anchor"
				d.Message = fmt.Sprintf("%s has no %s", t.rel, missingWhat(l))
			case len(t.res.Ambiguous) > 1:
				d.Severity, d.Code = 3, "ambiguous"
				d.Message = fmt.Sprintf("%q matches %d notes, using %s", l.Target, len(t.res.Ambiguous), t.rel)
			default:
				continue
			}
			diags = append(diags, d)
		}
	}
	_ = s.conn.notify("textDocument/publishDiagnostics", map[string]any{"uri": s.uri(rel), "diagnostics": diags})
}
