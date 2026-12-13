// Package vault indexes a folder of markdown notes: names, links, headings, tags.
package vault

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Vault is an in-memory index of all notes under Root. It is safe for concurrent use.
type Vault struct {
	Root string

	mu    sync.RWMutex
	notes map[string]*Note    // by Rel
	files map[string]struct{} // non-markdown files (attachments) by Rel
	names map[string][]string // lowercase base name, with and without extension -> Rel
}

func New(root string) *Vault {
	return &Vault{Root: filepath.Clean(root), notes: map[string]*Note{}, files: map[string]struct{}{}, names: map[string][]string{}}
}

// Load walks Root and parses every markdown file. Hidden directories (.git, .obsidian, ...) are skipped.
func (v *Vault) Load() error {
	notes := map[string]*Note{}
	files := map[string]struct{}{}
	err := filepath.WalkDir(v.Root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") && p != v.Root {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, ok := v.Rel(p)
		if !ok {
			return nil
		}
		if !IsNote(rel) {
			files[rel] = struct{}{}
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		notes[rel] = Parse(rel, string(b))
		return nil
	})
	v.mu.Lock()
	v.notes, v.files, v.names = notes, files, map[string][]string{}
	for rel := range notes {
		v.addName(rel)
	}
	for rel := range files {
		v.addName(rel)
	}
	v.mu.Unlock()
	return err
}

// IsNote reports whether a path is a markdown note.
func IsNote(p string) bool {
	ext := strings.ToLower(path.Ext(p))
	return ext == ".md" || ext == ".markdown"
}

// Rel converts an absolute path to a vault-relative slash path.
func (v *Vault) Rel(abs string) (string, bool) {
	r, err := filepath.Rel(v.Root, abs)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(r), true
}

// Abs converts a vault-relative path to an absolute one.
func (v *Vault) Abs(rel string) string { return filepath.Join(v.Root, filepath.FromSlash(rel)) }

// Set replaces the content of a note (from an editor buffer or disk).
func (v *Vault) Set(rel, text string) *Note {
	n := Parse(rel, text)
	v.mu.Lock()
	if !v.has(rel) {
		v.addName(rel)
	}
	v.notes[rel] = n
	v.mu.Unlock()
	return n
}

// Reload re-reads a file from disk, or forgets it if it is gone.
func (v *Vault) Reload(rel string) {
	b, err := os.ReadFile(v.Abs(rel))
	if err != nil {
		v.Remove(rel)
		return
	}
	if IsNote(rel) {
		v.Set(rel, string(b))
		return
	}
	v.mu.Lock()
	if !v.has(rel) {
		v.addName(rel)
	}
	v.files[rel] = struct{}{}
	v.mu.Unlock()
}

func (v *Vault) Remove(rel string) {
	v.mu.Lock()
	if v.has(rel) {
		for _, k := range nameKeys(rel) {
			v.names[k] = slicesDelete(v.names[k], rel)
			if len(v.names[k]) == 0 {
				delete(v.names, k)
			}
		}
	}
	delete(v.notes, rel)
	delete(v.files, rel)
	v.mu.Unlock()
}

func nameKeys(rel string) []string {
	base := strings.ToLower(path.Base(rel))
	if noExt := strings.TrimSuffix(base, path.Ext(base)); noExt != base {
		return []string{base, noExt}
	}
	return []string{base}
}

func (v *Vault) addName(rel string) {
	for _, k := range nameKeys(rel) {
		v.names[k] = append(v.names[k], rel)
	}
}

func slicesDelete(s []string, x string) []string {
	out := s[:0]
	for _, e := range s {
		if e != x {
			out = append(out, e)
		}
	}
	return out
}

func (v *Vault) Note(rel string) *Note {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.notes[rel]
}

// Notes returns all notes sorted by path.
func (v *Vault) Notes() []*Note {
	v.mu.RLock()
	out := make([]*Note, 0, len(v.notes))
	for _, n := range v.notes {
		out = append(out, n)
	}
	v.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out
}

// Files returns all attachments sorted by path.
func (v *Vault) Files() []string {
	v.mu.RLock()
	out := make([]string, 0, len(v.files))
	for f := range v.files {
		out = append(out, f)
	}
	v.mu.RUnlock()
	sort.Strings(out)
	return out
}

func noteName(rel string) string {
	base := path.Base(rel)
	return strings.TrimSuffix(base, path.Ext(base))
}

// Resolution is the result of resolving a link target.
type Resolution struct {
	Rel       string   // resolved note or attachment; empty if not found
	Ambiguous []string // all candidates when more than one matched
}

// Resolve finds what a link target refers to, the way Obsidian does: by name or by a
// path suffix, case-insensitively, with or without extension. from is the linking note,
// used for markdown links relative to it. An empty target refers to from itself.
func (v *Vault) Resolve(from, target string) Resolution {
	if target == "" {
		return Resolution{Rel: from}
	}
	v.mu.RLock()
	defer v.mu.RUnlock()

	// Explicitly relative paths ([text](../x.md), [[./x]]).
	if rel := path.Join(path.Dir(from), target); (strings.HasPrefix(target, "./") || strings.HasPrefix(target, "../")) && !strings.HasPrefix(rel, "..") {
		for _, c := range []string{rel, rel + ".md"} {
			if v.has(c) {
				return Resolution{Rel: c}
			}
		}
	}

	want := strings.ToLower(strings.TrimPrefix(target, "/"))
	var cands, attachments []string
	for _, rel := range v.names[path.Base(want)] {
		l := strings.ToLower(rel)
		for _, form := range []string{l, strings.TrimSuffix(l, path.Ext(l))} {
			if form == want || strings.HasSuffix(form, "/"+want) {
				if _, ok := v.notes[rel]; ok {
					cands = append(cands, rel)
				} else {
					attachments = append(attachments, rel)
				}
				break
			}
		}
	}
	if len(cands) == 0 {
		cands = attachments
	}
	switch len(cands) {
	case 0:
		return Resolution{}
	case 1:
		return Resolution{Rel: cands[0]}
	}
	// Like Obsidian: prefer a note next to the linking one, then the shortest path.
	dir := path.Dir(from)
	sort.Slice(cands, func(i, j int) bool {
		si, sj := path.Dir(cands[i]) == dir, path.Dir(cands[j]) == dir
		if si != sj {
			return si
		}
		di, dj := strings.Count(cands[i], "/"), strings.Count(cands[j], "/")
		if di != dj {
			return di < dj
		}
		return cands[i] < cands[j]
	})
	return Resolution{Rel: cands[0], Ambiguous: cands}
}

func (v *Vault) has(rel string) bool {
	if _, ok := v.notes[rel]; ok {
		return true
	}
	_, ok := v.files[rel]
	return ok
}

// LinkRef is a link together with the note that contains it.
type LinkRef struct {
	From string
	Link Link
}

// Backlinks returns all links that resolve to rel, sorted by source.
func (v *Vault) Backlinks(rel string) []LinkRef {
	var out []LinkRef
	for _, n := range v.Notes() {
		for _, l := range n.Links {
			if v.Resolve(n.Rel, l.Target).Rel == rel {
				out = append(out, LinkRef{From: n.Rel, Link: l})
			}
		}
	}
	return out
}

// FindHeading finds a heading by its text, case- and whitespace-insensitively.
func (n *Note) FindHeading(text string) (Heading, bool) {
	want := normHeading(text)
	for _, h := range n.Headings {
		if normHeading(h.Text) == want {
			return h, true
		}
	}
	return Heading{}, false
}

func (n *Note) FindBlock(id string) (Block, bool) {
	for _, b := range n.Blocks {
		if strings.EqualFold(b.ID, id) {
			return b, true
		}
	}
	return Block{}, false
}

func normHeading(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// LinkText returns the shortest target that uniquely names rel, as Obsidian writes new links.
func (v *Vault) LinkText(rel string) string {
	name := rel
	if IsNote(rel) {
		name = strings.TrimSuffix(rel, path.Ext(rel))
	}
	parts := strings.Split(name, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		cand := strings.Join(parts[i:], "/")
		if r := v.Resolve("", cand); r.Rel == rel && len(r.Ambiguous) == 0 {
			return cand
		}
	}
	return name
}

// Tags returns every tag with the notes that use it.
func (v *Vault) Tags() map[string][]string {
	out := map[string][]string{}
	for _, n := range v.Notes() {
		seen := map[string]bool{}
		for _, t := range n.Tags {
			if !seen[t.Name] {
				seen[t.Name] = true
				out[t.Name] = append(out[t.Name], n.Rel)
			}
		}
	}
	return out
}

// Section returns the line range [from, to) of the part of the note a link points to:
// the block with the given id, the heading with its subsections, or, when both are
// empty, the whole note without front matter. ok is false if the heading or block
// does not exist; the range is then the whole note.
func (n *Note) Section(heading, block string) (from, to int, ok bool) {
	lines := strings.Split(n.Text, "\n")
	from, to = 0, len(lines)
	switch {
	case block != "":
		b, found := n.FindBlock(block)
		if !found {
			return from, to, false
		}
		from, to = b.Range.Start.Line, b.Range.Start.Line+1
		// A block id on its own line marks the paragraph above.
		if strings.TrimSpace(lines[from]) == "^"+b.ID {
			for from > 0 && strings.TrimSpace(lines[from-1]) != "" {
				from--
			}
		}
	case heading != "":
		h, found := n.FindHeading(heading)
		if !found {
			return from, to, false
		}
		from = h.Range.Start.Line
		for _, o := range n.Headings {
			if o.Range.Start.Line > from && o.Level <= h.Level {
				to = o.Range.Start.Line
				break
			}
		}
	default:
		from = FrontMatterLines(n.Text)
	}
	return from, to, true
}

// FrontMatterLines is the number of lines taken by YAML front matter at the start
// of text, delimiters included; 0 if there is none.
func FrontMatterLines(text string) int {
	lines := strings.SplitN(text, "\n", 2)
	if strings.TrimSpace(lines[0]) != "---" || len(lines) < 2 {
		return 0
	}
	for i, l := range strings.Split(lines[1], "\n") {
		if t := strings.TrimSpace(l); t == "---" || t == "..." {
			return i + 2
		}
	}
	return 0
}
