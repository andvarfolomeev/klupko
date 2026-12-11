package lsp

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/andvarfolomeev/klupko/internal/vault"
)

var tagPrefixRe = regexp.MustCompile(`(?:^|[\s(,])#([\p{L}\p{N}_/-]*)$`)

func (s *Server) completion(p *TextDocumentPositionParams) (any, error) {
	rel, ok := s.rel(p.TextDocument.URI)
	n := s.vault.Note(rel)
	if !ok || n == nil {
		return nil, nil
	}
	line := vault.Line(n.Text, p.Position.Line)
	cur := vault.ByteOffset(line, p.Position.Char)
	before, after := line[:cur], line[cur:]
	pos := func(b int) Position { return Position{Line: p.Position.Line, Char: vault.UTF16Len(line[:b])} }

	// Inside an unclosed [[ before the cursor?
	if open := strings.LastIndex(before, "[["); open >= 0 && !strings.Contains(before[open:], "]]") {
		inner := before[open+2:]
		embed := open > 0 && line[open-1] == '!'
		closing := "]]"
		if strings.HasPrefix(after, "]]") {
			closing = ""
		}
		start := open + 2
		switch {
		case strings.Contains(inner, "|"):
			return nil, nil
		case strings.Contains(inner, "#^"):
			i := strings.Index(inner, "#^")
			return s.completeBlocks(rel, inner[:i], Range{Start: pos(start + i + 2), End: pos(cur)}, closing), nil
		case strings.Contains(inner, "#"):
			i := strings.Index(inner, "#")
			return s.completeHeadings(rel, inner[:i], Range{Start: pos(start + i + 1), End: pos(cur)}, closing), nil
		default:
			return s.completeNotes(rel, Range{Start: pos(start), End: pos(cur)}, closing, embed), nil
		}
	}

	if m := tagPrefixRe.FindStringSubmatchIndex(before); m != nil && !isHeadingMarker(before) {
		return s.completeTags(Range{Start: pos(m[2]), End: pos(cur)}), nil
	}
	return nil, nil
}

// isHeadingMarker reports whether the text is just "#", "##", ... at the start of a line,
// which is a heading being typed, not a tag.
func isHeadingMarker(s string) bool {
	t := strings.TrimLeft(s, " ")
	return t != "" && strings.Trim(t, "#") == ""
}

type completionList struct {
	IsIncomplete bool             `json:"isIncomplete"`
	Items        []CompletionItem `json:"items"`
}

func (s *Server) completeNotes(from string, rng Range, closing string, embed bool) completionList {
	var items []CompletionItem
	add := func(label, detail, insert string, kind int, sort string) {
		items = append(items, CompletionItem{
			Label:      label,
			Kind:       kind,
			Detail:     detail,
			SortText:   sort + label,
			FilterText: label,
			TextEdit:   &TextEdit{Range: rng, NewText: insert + closing},
		})
	}
	for _, n := range s.vault.Notes() {
		if n.Rel == from {
			continue
		}
		link := s.vault.LinkText(n.Rel)
		detail := n.Rel
		if t := n.Title(); t != n.Name() {
			detail = t + " · " + n.Rel
		}
		add(n.Name(), detail, link, kindFile, "1")
		for _, a := range n.Aliases {
			add(a, "alias of "+n.Rel, link+"|"+a, kindReference, "2")
		}
	}
	for _, f := range s.vault.Files() {
		order := "3"
		if embed {
			order = "0"
		}
		add(path.Base(f), f, s.vault.LinkText(f), kindFile, order)
	}
	// Targets that are linked but do not exist yet, so they can be linked again consistently.
	seen := map[string]bool{}
	for _, n := range s.vault.Notes() {
		for _, l := range n.Links {
			if l.Wiki && l.Target != "" && !seen[strings.ToLower(l.Target)] && s.vault.Resolve(n.Rel, l.Target).Rel == "" {
				seen[strings.ToLower(l.Target)] = true
				add(l.Target, "not created yet", l.Target, kindText, "4")
			}
		}
	}
	return completionList{Items: items}
}

func (s *Server) completeHeadings(from, target string, rng Range, closing string) completionList {
	n := s.targetNote(from, target)
	items := []CompletionItem{}
	if n == nil {
		return completionList{Items: items}
	}
	for i, h := range n.Headings {
		items = append(items, CompletionItem{
			Label:    h.Text,
			Kind:     kindReference,
			Detail:   strings.Repeat("#", h.Level),
			SortText: fmt.Sprintf("%05d", i),
			TextEdit: &TextEdit{Range: rng, NewText: h.Text + closing},
		})
	}
	return completionList{Items: items}
}

func (s *Server) completeBlocks(from, target string, rng Range, closing string) completionList {
	n := s.targetNote(from, target)
	items := []CompletionItem{}
	if n == nil {
		return completionList{Items: items}
	}
	lines := strings.Split(n.Text, "\n")
	for i, b := range n.Blocks {
		text := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(lines[b.Range.Start.Line]), "^"+b.ID))
		items = append(items, CompletionItem{
			Label:      b.ID,
			Kind:       kindReference,
			Detail:     text,
			FilterText: b.ID + " " + text,
			SortText:   fmt.Sprintf("%05d", i),
			TextEdit:   &TextEdit{Range: rng, NewText: b.ID + closing},
		})
	}
	return completionList{Items: items}
}

func (s *Server) targetNote(from, target string) *vault.Note {
	rel := s.vault.Resolve(from, strings.TrimSpace(target)).Rel
	if rel == "" {
		return nil
	}
	return s.vault.Note(rel)
}

func (s *Server) completeTags(rng Range) completionList {
	tags := s.vault.Tags()
	names := make([]string, 0, len(tags))
	for t := range tags {
		names = append(names, t)
	}
	sort.Slice(names, func(i, j int) bool { return len(tags[names[i]]) > len(tags[names[j]]) })
	items := make([]CompletionItem, 0, len(names))
	for i, t := range names {
		items = append(items, CompletionItem{
			Label:    t,
			Kind:     kindKeyword,
			Detail:   fmt.Sprintf("%d notes", len(tags[t])),
			SortText: fmt.Sprintf("%05d", i),
			TextEdit: &TextEdit{Range: rng, NewText: t},
		})
	}
	return completionList{Items: items}
}
