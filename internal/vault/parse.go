package vault

import (
	"regexp"
	"strings"
	"unicode/utf16"

	"gopkg.in/yaml.v3"
)

// Pos is an LSP position: zero-based line and UTF-16 column.
type Pos struct {
	Line int `json:"line"`
	Char int `json:"character"`
}

// Range is an LSP range.
type Range struct {
	Start Pos `json:"start"`
	End   Pos `json:"end"`
}

// Contains reports whether p lies inside r (end inclusive, so the cursor right after "]]" still counts).
func (r Range) Contains(p Pos) bool {
	if p.Line < r.Start.Line || p.Line > r.End.Line {
		return false
	}
	if p.Line == r.Start.Line && p.Char < r.Start.Char {
		return false
	}
	if p.Line == r.End.Line && p.Char > r.End.Char {
		return false
	}
	return true
}

// Link is a [[wikilink]], ![[embed]] or [text](relative.md) in a note.
type Link struct {
	Target  string // note part, e.g. "folder/note"; empty for [[#heading]] links to the same note
	Heading string // part after '#', without '^'
	Block   string // part after '#^'
	Alias   string // part after '|'
	Embed   bool
	Wiki    bool  // false for markdown links
	Range   Range // the whole link including brackets
	// TargetRange covers Target (the text to replace when the target note is renamed).
	TargetRange Range
	// HeadingRange covers the heading after '#', if any (still URL-escaped in markdown links).
	HeadingRange Range
}

type Heading struct {
	Level int
	Text  string
	Range Range // the whole heading line
}

type Block struct {
	ID    string
	Range Range // the "^id" marker
}

type Tag struct {
	Name  string // without '#'
	Range Range  // empty for tags from front matter
}

// Note is a parsed markdown file.
type Note struct {
	Rel      string // vault-relative path with forward slashes, e.g. "dir/note.md"
	Text     string
	Aliases  []string
	Tags     []Tag
	Headings []Heading
	Blocks   []Block
	Links    []Link
	Lines    int
}

// Name is the file name without extension: what [[links]] refer to.
func (n *Note) Name() string { return noteName(n.Rel) }

// Title is the first h1 if any, otherwise the name.
func (n *Note) Title() string {
	for _, h := range n.Headings {
		if h.Level == 1 {
			return h.Text
		}
	}
	return n.Name()
}

var (
	wikiRe    = regexp.MustCompile(`(!?)\[\[([^\[\]\n]+?)\]\]`)
	mdLinkRe  = regexp.MustCompile(`(!?)\[([^\]\n]*)\]\(([^)\s]+)\)`)
	headingRe = regexp.MustCompile(`^(#{1,6})\s+(.*?)\s*#*\s*$`)
	blockRe   = regexp.MustCompile(`\s\^([A-Za-z0-9-]+)\s*$`)
	tagRe     = regexp.MustCompile(`(?:^|[\s(,])#([\p{L}\p{N}_/-]*[\p{L}_/-][\p{L}\p{N}_/-]*)`)
	codeRe    = regexp.MustCompile("`[^`\n]*`")
)

// Parse parses markdown text of the note at rel.
func Parse(rel, text string) *Note {
	n := &Note{Rel: rel, Text: text}
	lines := strings.Split(text, "\n")
	n.Lines = len(lines)

	start := 0
	if len(lines) > 0 && strings.TrimRight(lines[0], "\r") == "---" {
		for i := 1; i < len(lines); i++ {
			if l := strings.TrimRight(lines[i], "\r"); l == "---" || l == "..." {
				n.parseFrontMatter(strings.Join(lines[1:i], "\n"))
				start = i + 1
				break
			}
		}
	}

	fence := ""
	for i := start; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], "\r")
		trimmed := strings.TrimLeft(line, " ")
		if fence != "" {
			if strings.HasPrefix(trimmed, fence) {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			fence = trimmed[:3]
			continue
		}
		n.parseLine(i, line)
	}
	return n
}

func (n *Note) parseFrontMatter(src string) {
	var fm struct {
		Aliases any `yaml:"aliases"`
		Alias   any `yaml:"alias"`
		Tags    any `yaml:"tags"`
		Tag     any `yaml:"tag"`
	}
	if yaml.Unmarshal([]byte(src), &fm) != nil {
		return
	}
	n.Aliases = append(stringList(fm.Aliases), stringList(fm.Alias)...)
	for _, t := range append(stringList(fm.Tags), stringList(fm.Tag)...) {
		n.Tags = append(n.Tags, Tag{Name: strings.TrimPrefix(t, "#")})
	}
}

// stringList accepts both YAML lists and comma separated strings.
func stringList(v any) []string {
	var out []string
	switch v := v.(type) {
	case string:
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
	case []any:
		for _, e := range v {
			if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	}
	return out
}

func (n *Note) parseLine(i int, line string) {
	// Blank out inline code so links and tags inside it are ignored, keeping byte offsets.
	masked := codeRe.ReplaceAllStringFunc(line, func(s string) string { return strings.Repeat(" ", len(s)) })
	col := func(b int) int { return UTF16Len(line[:b]) }
	rng := func(a, b int) Range { return Range{Pos{i, col(a)}, Pos{i, col(b)}} }

	if m := headingRe.FindStringSubmatch(masked); m != nil {
		n.Headings = append(n.Headings, Heading{Level: len(m[1]), Text: m[2], Range: rng(0, len(line))})
	}
	if m := blockRe.FindStringSubmatchIndex(masked); m != nil {
		n.Blocks = append(n.Blocks, Block{ID: line[m[2]:m[3]], Range: rng(m[2]-1, m[3])})
	}

	for _, m := range wikiRe.FindAllStringSubmatchIndex(masked, -1) {
		inner, innerStart := line[m[4]:m[5]], m[4]
		l := Link{Embed: m[3] > m[2], Wiki: true, Range: rng(m[0], m[1])}
		ref := inner
		if p := strings.IndexByte(inner, '|'); p >= 0 {
			ref, l.Alias = inner[:p], inner[p+1:]
		}
		target := ref
		if p := strings.IndexByte(ref, '#'); p >= 0 {
			target = ref[:p]
			if sub := ref[p+1:]; strings.HasPrefix(sub, "^") {
				l.Block = sub[1:]
			} else {
				l.Heading = sub
				l.HeadingRange = rng(innerStart+p+1, innerStart+len(ref))
			}
		}
		l.Target = strings.TrimSpace(target)
		lead := len(target) - len(strings.TrimLeft(target, " "))
		l.TargetRange = rng(innerStart+lead, innerStart+lead+len(l.Target))
		n.Links = append(n.Links, l)
	}

	for _, m := range mdLinkRe.FindAllStringSubmatchIndex(masked, -1) {
		dest := line[m[6]:m[7]]
		if strings.Contains(dest, "://") || strings.HasPrefix(dest, "mailto:") {
			continue
		}
		target := dest
		l := Link{Embed: m[3] > m[2], Range: rng(m[0], m[1]), Alias: line[m[4]:m[5]]}
		if p := strings.IndexByte(dest, '#'); p >= 0 {
			target = dest[:p]
			if sub := dest[p+1:]; strings.HasPrefix(sub, "^") {
				l.Block = sub[1:]
			} else {
				l.Heading = strings.ReplaceAll(sub, "%20", " ")
				l.HeadingRange = rng(m[6]+p+1, m[7])
			}
		}
		l.TargetRange = rng(m[6], m[6]+len(target))
		l.Target = strings.ReplaceAll(target, "%20", " ")
		n.Links = append(n.Links, l)
	}

	for _, m := range tagRe.FindAllStringSubmatchIndex(masked, -1) {
		n.Tags = append(n.Tags, Tag{Name: line[m[2]:m[3]], Range: rng(m[2]-1, m[3])})
	}
}

// UTF16Len is the length of s in UTF-16 code units, the LSP column unit.
func UTF16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// ByteOffset converts a UTF-16 column on a line to a byte offset.
func ByteOffset(line string, char int) int {
	n := 0
	for i, r := range line {
		if n >= char {
			return i
		}
		n += utf16.RuneLen(r)
	}
	return len(line)
}

// Line returns line i of text without the trailing \r.
func Line(text string, i int) string {
	for ; i > 0; i-- {
		p := strings.IndexByte(text, '\n')
		if p < 0 {
			return ""
		}
		text = text[p+1:]
	}
	if p := strings.IndexByte(text, '\n'); p >= 0 {
		text = text[:p]
	}
	return strings.TrimRight(text, "\r")
}
