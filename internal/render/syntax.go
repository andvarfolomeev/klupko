package render

import (
	"bytes"
	"regexp"
	"strings"
	"unicode"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

// Obsidian syntax on top of CommonMark: [[wikilinks]], ![[embeds]], #tags, ^block-ids,
// $math$ and $$math$$ blocks, > [!callouts].

var (
	KindWiki       = ast.NewNodeKind("Wiki")
	KindEmbedBlock = ast.NewNodeKind("EmbedBlock")
	KindTag        = ast.NewNodeKind("Tag")
	KindBlockID    = ast.NewNodeKind("BlockID")
	KindMath       = ast.NewNodeKind("Math")
	KindMathBlock  = ast.NewNodeKind("MathBlock")
	KindCallout    = ast.NewNodeKind("Callout")
)

// Wiki is a [[wikilink]] or an ![[embed]].
type Wiki struct {
	ast.BaseInline
	Target  string // note part; empty for [[#heading]] in the same note
	Heading string
	Block   string
	Alias   string
	Embed   bool
}

func (n *Wiki) Kind() ast.NodeKind            { return KindWiki }
func (n *Wiki) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }
func (n *Wiki) raw() string                   { return wikiRaw(n.Target, n.Heading, n.Block) }
func wikiRaw(target, heading, block string) string {
	s := target
	if heading != "" {
		s += "#" + heading
	}
	if block != "" {
		s += "#^" + block
	}
	return s
}

// EmbedBlock is an ![[embed]] alone in its paragraph, rendered as a block.
type EmbedBlock struct {
	ast.BaseBlock
	Wiki *Wiki
}

func (n *EmbedBlock) Kind() ast.NodeKind            { return KindEmbedBlock }
func (n *EmbedBlock) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }

// Tag is a #tag in text.
type Tag struct {
	ast.BaseInline
	Name string
}

func (n *Tag) Kind() ast.NodeKind            { return KindTag }
func (n *Tag) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }

// BlockID is the ^id marker that names a paragraph or list item.
type BlockID struct {
	ast.BaseInline
	ID string
}

func (n *BlockID) Kind() ast.NodeKind            { return KindBlockID }
func (n *BlockID) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }

// Math is inline TeX: $x$, or $$x$$ for display style within a line.
type Math struct {
	ast.BaseInline
	TeX     string
	Display bool
}

func (n *Math) Kind() ast.NodeKind            { return KindMath }
func (n *Math) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }

// MathBlock is a $$ … $$ block.
type MathBlock struct {
	ast.BaseBlock
	TeX strings.Builder
}

func (n *MathBlock) Kind() ast.NodeKind            { return KindMathBlock }
func (n *MathBlock) IsRaw() bool                   { return true }
func (n *MathBlock) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }

// Callout is a blockquote that starts with [!type] Title.
type Callout struct {
	ast.BaseBlock
	Variant string // lower case, e.g. "note"
	Title   string // raw text, empty for the default
	Fold    byte   // '+' open, '-' closed, 0 not foldable
}

func (n *Callout) Kind() ast.NodeKind            { return KindCallout }
func (n *Callout) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }

// ---------- inline parsers

type wikiParser struct{}

func (wikiParser) Trigger() []byte { return []byte{'[', '!'} }

func (wikiParser) Parse(_ ast.Node, block text.Reader, _ parser.Context) ast.Node {
	line, _ := block.PeekLine()
	embed := len(line) > 0 && line[0] == '!'
	if embed {
		line = line[1:]
	}
	if !bytes.HasPrefix(line, []byte("[[")) {
		return nil
	}
	end := bytes.Index(line[2:], []byte("]]"))
	if end <= 0 {
		return nil
	}
	inner := string(line[2 : 2+end])
	if strings.ContainsAny(inner, "[]\n") || strings.TrimSpace(inner) == "" {
		return nil
	}
	n := &Wiki{Embed: embed}
	ref := inner
	if p := strings.IndexByte(inner, '|'); p >= 0 {
		ref, n.Alias = inner[:p], inner[p+1:]
	}
	target := ref
	if p := strings.IndexByte(ref, '#'); p >= 0 {
		target = ref[:p]
		if sub := ref[p+1:]; strings.HasPrefix(sub, "^") {
			n.Block = sub[1:]
		} else {
			n.Heading = sub
		}
	}
	n.Target = strings.TrimSpace(target)
	consumed := 2 + end + 2
	if embed {
		consumed++
	}
	block.Advance(consumed)
	return n
}

var tagRe = regexp.MustCompile(`^#([\p{L}\p{N}_/-]*[\p{L}_/-][\p{L}\p{N}_/-]*)`)

type tagParser struct{}

func (tagParser) Trigger() []byte { return []byte{'#'} }

func (tagParser) Parse(_ ast.Node, block text.Reader, _ parser.Context) ast.Node {
	if p := block.PrecendingCharacter(); !unicode.IsSpace(p) && p != '(' && p != ',' {
		return nil
	}
	line, _ := block.PeekLine()
	m := tagRe.FindSubmatch(line)
	if m == nil {
		return nil
	}
	block.Advance(len(m[0]))
	return &Tag{Name: string(m[1])}
}

var blockIDRe = regexp.MustCompile(`^\^([A-Za-z0-9-]+)[ \t]*\r?\n?$`)

type blockIDParser struct{}

func (blockIDParser) Trigger() []byte { return []byte{'^'} }

func (blockIDParser) Parse(_ ast.Node, block text.Reader, _ parser.Context) ast.Node {
	if !unicode.IsSpace(block.PrecendingCharacter()) {
		return nil
	}
	line, _ := block.PeekLine()
	m := blockIDRe.FindSubmatch(line)
	if m == nil {
		return nil
	}
	block.Advance(len(bytes.TrimRight(line, "\r\n")))
	return &BlockID{ID: string(m[1])}
}

type mathParser struct{}

func (mathParser) Trigger() []byte { return []byte{'$'} }

func (mathParser) Parse(_ ast.Node, block text.Reader, _ parser.Context) ast.Node {
	line, _ := block.PeekLine()
	if bytes.HasPrefix(line, []byte("$$")) {
		end := bytes.Index(line[2:], []byte("$$"))
		if end < 0 || len(bytes.TrimSpace(line[2:2+end])) == 0 {
			return nil
		}
		block.Advance(2 + end + 2)
		return &Math{TeX: string(bytes.TrimSpace(line[2 : 2+end])), Display: true}
	}
	// Like Obsidian and pandoc: no space after the opening $, none before the
	// closing one, and no digit right after it, so "$5 and $6" stays text.
	if len(line) < 3 || line[1] == ' ' || line[1] == '\t' || line[1] == '$' {
		return nil
	}
	for i := 2; i < len(line); i++ {
		switch line[i] {
		case '\n':
			return nil
		case '$':
			if p := line[i-1]; p == ' ' || p == '\t' || p == '\\' {
				continue
			}
			if i+1 < len(line) && line[i+1] >= '0' && line[i+1] <= '9' {
				continue
			}
			block.Advance(i + 1)
			return &Math{TeX: string(line[1:i])}
		}
	}
	return nil
}

// ---------- block parser for $$ … $$

type mathBlockParser struct{}

func (mathBlockParser) Trigger() []byte { return []byte{'$'} }

func (mathBlockParser) Open(_ ast.Node, reader text.Reader, pc parser.Context) (ast.Node, parser.State) {
	line, _ := reader.PeekLine()
	pos := pc.BlockOffset()
	if pos < 0 || !bytes.HasPrefix(line[pos:], []byte("$$")) {
		return nil, parser.NoChildren
	}
	rest := bytes.TrimSpace(line[pos+2:])
	n := &MathBlock{}
	reader.AdvanceToEOL()
	if len(rest) >= 2 && bytes.HasSuffix(rest, []byte("$$")) {
		n.TeX.Write(bytes.TrimSpace(rest[:len(rest)-2]))
		return n, parser.Close
	}
	if len(rest) > 0 {
		n.TeX.Write(rest)
		n.TeX.WriteByte('\n')
	}
	return n, parser.NoChildren
}

func (mathBlockParser) Continue(node ast.Node, reader text.Reader, _ parser.Context) parser.State {
	n := node.(*MathBlock)
	line, _ := reader.PeekLine()
	if line == nil {
		return parser.Close
	}
	t := bytes.TrimSpace(line)
	if bytes.HasSuffix(t, []byte("$$")) {
		n.TeX.Write(bytes.TrimSpace(t[:len(t)-2]))
		reader.AdvanceToEOL()
		return parser.Close
	}
	n.TeX.Write(bytes.TrimRight(line, "\r\n"))
	n.TeX.WriteByte('\n')
	reader.AdvanceToEOL()
	return parser.Continue | parser.NoChildren
}

func (mathBlockParser) Close(ast.Node, text.Reader, parser.Context) {}
func (mathBlockParser) CanInterruptParagraph() bool                 { return true }
func (mathBlockParser) CanAcceptIndentedLine() bool                 { return false }
