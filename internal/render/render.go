// Package render turns markdown notes into HTML for the browser preview:
// CommonMark with GFM and footnotes, plus Obsidian syntax ([[wikilinks]],
// ![[embeds]], #tags, ^block-ids, callouts, $math$). Raw HTML is not passed
// through. Mermaid diagrams and math are left for the browser to draw
// (pre.mermaid, .math). Blocks of the document carry data-line, the zero-based
// source line they start on, for scrolling the preview along with the editor.
package render

import (
	"bytes"
	"fmt"
	"html"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	gmhtml "github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
	"gopkg.in/yaml.v3"

	"github.com/andvarfolomeev/klupko/internal/vault"
)

// Ref is what a link resolves to: a markdown document or another file.
type Ref struct {
	Doc string // URI of a markdown document
	URL string // for other files: the URL the browser loads it from
}

// Resolver connects the renderer to the documents around it.
type Resolver interface {
	// Resolve finds what a link in doc points to. target is the note part of a
	// [[wikilink]] (wiki) or the path of a markdown link or image, unescaped and
	// without the #fragment.
	Resolve(doc, target string, wiki bool) (Ref, bool)
	// Text returns the source of a markdown document, for embeds.
	Text(doc string) (string, bool)
}

// Options change how markdown is read.
type Options struct {
	// HardWraps renders every newline in a paragraph as a line break, as
	// Obsidian does by default.
	HardWraps bool
}

// maxDepth limits nested embeds.
const maxDepth = 4

// Render renders the markdown source of document doc to HTML.
func Render(doc, src string, r Resolver, o Options) string {
	st := &state{r: r, o: o}
	return st.render(doc, src, true)
}

type state struct {
	r     Resolver
	o     Options
	stack []string // documents being rendered, outermost first
}

func (st *state) render(doc, src string, top bool) string {
	st.stack = append(st.stack, doc)
	defer func() { st.stack = st.stack[:len(st.stack)-1] }()

	var out bytes.Buffer
	if top {
		if n := vault.FrontMatterLines(src); n > 0 {
			lines := strings.SplitAfter(src, "\n")
			out.WriteString(properties(strings.Join(lines[1:n-1], "")))
			// Blank the front matter out, keeping line numbers.
			src = strings.Repeat("\n", n) + strings.Join(lines[n:], "")
		}
	}

	ropts := []renderer.Option{renderer.WithNodeRenderers(util.Prioritized(&htmlRenderer{st: st, doc: doc}, 100))}
	if st.o.HardWraps {
		ropts = append(ropts, gmhtml.WithHardWraps())
	}
	md := goldmark.New(
		goldmark.WithExtensions(extension.GFM, extension.Footnote),
		goldmark.WithParserOptions(
			parser.WithBlockParsers(util.Prioritized(mathBlockParser{}, 750)),
			parser.WithInlineParsers(
				util.Prioritized(wikiParser{}, 150),
				util.Prioritized(tagParser{}, 500),
				util.Prioritized(blockIDParser{}, 500),
				util.Prioritized(mathParser{}, 500),
			),
			parser.WithASTTransformers(util.Prioritized(&transformer{st: st, doc: doc, lines: top}, 100)),
		),
		goldmark.WithRendererOptions(ropts...),
	)
	if err := md.Convert([]byte(src), &out); err != nil {
		return `<p class="error">` + html.EscapeString(err.Error()) + `</p>`
	}
	return out.String()
}

// properties renders front matter as a table.
func properties(src string) string {
	var root yaml.Node
	if yaml.Unmarshal([]byte(src), &root) != nil || len(root.Content) == 0 || root.Content[0].Kind != yaml.MappingNode {
		return `<pre class="properties">` + html.EscapeString(src) + "</pre>\n"
	}
	m := root.Content[0]
	var b strings.Builder
	b.WriteString(`<details class="properties"><summary>Properties</summary><table>`)
	for i := 0; i+1 < len(m.Content); i += 2 {
		k, v := m.Content[i], m.Content[i+1]
		var val string
		switch v.Kind {
		case yaml.ScalarNode:
			val = v.Value
		case yaml.SequenceNode:
			var parts []string
			for _, e := range v.Content {
				parts = append(parts, e.Value)
			}
			val = strings.Join(parts, ", ")
		default:
			out, _ := yaml.Marshal(v)
			val = strings.TrimSpace(string(out))
		}
		fmt.Fprintf(&b, "<tr><th>%s</th><td>%s</td></tr>", html.EscapeString(k.Value), html.EscapeString(val))
	}
	b.WriteString("</table></details>\n")
	return b.String()
}

// Slug turns heading text into an element id; links to headings use the same function.
func Slug(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(r)
		case unicode.IsSpace(r) || r == '-' || r == '_':
			dash = true
		}
	}
	return b.String()
}

func anchor(heading, block string) string {
	switch {
	case block != "":
		return "^" + block
	case heading != "":
		// [[note#A#B]] points to B under A.
		return Slug(heading[strings.LastIndexByte(heading, '#')+1:])
	}
	return ""
}

// docHref is the preview URL of a document, so links can be opened in a new tab.
func docHref(doc, anchor string) string {
	h := "?doc=" + url.QueryEscape(doc)
	if anchor != "" {
		h += "#" + url.PathEscape(anchor)
	}
	return h
}

// ---------- AST transformer

var calloutRe = regexp.MustCompile(`^\s*\[!([\w-]+)\]([+-]?)[ \t]*(.*?)\s*$`)

type transformer struct {
	st    *state
	doc   string
	lines bool // add data-line
}

func (t *transformer) Transform(doc *ast.Document, reader text.Reader, _ parser.Context) {
	src := reader.Source()
	var quotes []*ast.Blockquote
	var embeds []ast.Node
	var lines []ast.Node
	ids := map[string]int{}
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Blockquote:
			quotes = append(quotes, n)
		case *ast.Paragraph, *ast.TextBlock:
			if w := soleEmbed(n, src); w != nil {
				embeds = append(embeds, n)
			}
		case *ast.Heading:
			id := Slug(string(n.Lines().Value(src)))
			if id == "" {
				id = "section"
			}
			if c := ids[id]; c > 0 {
				ids[id] = c + 1
				id = fmt.Sprintf("%s-%d", id, c)
			} else {
				ids[id] = 1
			}
			n.SetAttributeString("id", []byte(id))
		case *ast.Link:
			t.link(n)
		case *ast.Image:
			t.image(n)
		}
		if t.lines && n.Type() == ast.TypeBlock && n.Kind() != ast.KindDocument && n.Kind() != ast.KindTextBlock &&
			n.Kind() != east.KindTableRow && n.Kind() != east.KindTableHeader && n.Kind() != east.KindTableCell {
			lines = append(lines, n)
		}
		return ast.WalkContinue, nil
	})

	for _, p := range embeds {
		w := soleEmbed(p, src)
		e := &EmbedBlock{Wiki: w}
		e.SetPos(p.Pos())
		p.Parent().ReplaceChild(p.Parent(), p, e)
		if t.lines {
			lines = append(lines, e)
		}
	}
	for _, q := range quotes {
		if c := callout(q, src); c != nil {
			if t.lines {
				lines = append(lines, c)
			}
		}
	}
	if t.lines {
		starts := lineStarts(src)
		for _, n := range lines {
			if n.Parent() == nil {
				continue // replaced
			}
			if off := pos(n); off >= 0 {
				n.SetAttributeString("data-line", []byte(strconv.Itoa(lineOf(starts, off))))
			}
		}
	}
}

// soleEmbed returns the embed that is the only content of a paragraph.
func soleEmbed(p ast.Node, src []byte) *Wiki {
	var w *Wiki
	for c := p.FirstChild(); c != nil; c = c.NextSibling() {
		switch c := c.(type) {
		case *Wiki:
			if !c.Embed || w != nil {
				return nil
			}
			w = c
		case *ast.Text:
			if c.Segment.Len() > 0 && strings.TrimSpace(string(c.Segment.Value(src))) != "" {
				return nil
			}
		default:
			return nil
		}
	}
	return w
}

// callout turns a blockquote starting with [!type] into a Callout in place.
func callout(q *ast.Blockquote, src []byte) *Callout {
	p, ok := q.FirstChild().(*ast.Paragraph)
	if !ok || p.Lines().Len() == 0 {
		return nil
	}
	first := p.Lines().At(0)
	m := calloutRe.FindSubmatch(first.Value(src))
	if m == nil {
		return nil
	}
	c := &Callout{Variant: strings.ToLower(string(m[1])), Title: string(m[3])}
	if len(m[2]) > 0 {
		c.Fold = m[2][0]
	}
	// Drop the inlines of the first line: everything up to the first line break.
	for n := p.FirstChild(); n != nil; {
		next := n.NextSibling()
		brk := false
		if t, ok := n.(*ast.Text); ok && (t.SoftLineBreak() || t.HardLineBreak()) {
			brk = true
		}
		p.RemoveChild(p, n)
		if brk {
			break
		}
		n = next
	}
	if p.FirstChild() == nil {
		q.RemoveChild(q, p)
	}
	c.SetPos(q.Pos())
	for n := q.FirstChild(); n != nil; {
		next := n.NextSibling()
		c.AppendChild(c, n)
		n = next
	}
	q.Parent().ReplaceChild(q.Parent(), q, c)
	return c
}

func pos(n ast.Node) int {
	if n.Pos() >= 0 {
		return n.Pos()
	}
	if n.Type() == ast.TypeBlock && n.Lines().Len() > 0 {
		return n.Lines().At(0).Start
	}
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		if p := pos(c); p >= 0 {
			return p
		}
	}
	return -1
}

func lineStarts(src []byte) []int {
	starts := []int{0}
	for i, c := range src {
		if c == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

func lineOf(starts []int, off int) int {
	lo, hi := 0, len(starts)
	for hi-lo > 1 {
		mid := (lo + hi) / 2
		if starts[mid] <= off {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo
}

var schemeRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*:`)

// split separates a link destination into an unescaped path and a fragment.
// external is set for URLs with a scheme.
func split(dest string) (p, frag string, external bool) {
	if schemeRe.MatchString(dest) || strings.HasPrefix(dest, "//") {
		return "", "", true
	}
	p, frag, _ = strings.Cut(dest, "#")
	if u, err := url.PathUnescape(p); err == nil {
		p = u
	}
	if u, err := url.PathUnescape(frag); err == nil {
		frag = u
	}
	return p, frag, false
}

func (t *transformer) link(n *ast.Link) {
	p, frag, external := split(string(n.Destination))
	if external {
		return
	}
	a := ""
	if frag != "" {
		if strings.HasPrefix(frag, "^") {
			a = frag
		} else {
			a = Slug(frag)
		}
	}
	if p == "" {
		n.Destination = []byte("#" + url.PathEscape(a))
		return
	}
	ref, ok := t.st.r.Resolve(t.doc, p, false)
	switch {
	case !ok:
		n.SetAttributeString("class", []byte("unresolved"))
	case ref.Doc != "":
		n.Destination = []byte(docHref(ref.Doc, a))
		n.SetAttributeString("data-doc", []byte(ref.Doc))
		if a != "" {
			n.SetAttributeString("data-anchor", []byte(a))
		}
	default:
		n.Destination = []byte(ref.URL)
	}
}

func (t *transformer) image(n *ast.Image) {
	p, _, external := split(string(n.Destination))
	if external || p == "" {
		return
	}
	if ref, ok := t.st.r.Resolve(t.doc, p, false); ok && ref.URL != "" {
		n.Destination = []byte(ref.URL)
	}
}

// ---------- HTML

type htmlRenderer struct {
	st  *state
	doc string
}

func (r *htmlRenderer) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(KindWiki, r.wiki)
	reg.Register(KindEmbedBlock, r.embedBlock)
	reg.Register(KindTag, r.tag)
	reg.Register(KindBlockID, r.blockID)
	reg.Register(KindMath, r.math)
	reg.Register(KindMathBlock, r.mathBlock)
	reg.Register(KindCallout, r.callout)
	reg.Register(ast.KindFencedCodeBlock, r.fencedCode)
}

func esc(s string) string { return html.EscapeString(s) }

// lineAttr renders the data-line attribute of n, if any.
func lineAttr(n ast.Node) string {
	if v, ok := n.AttributeString("data-line"); ok {
		return fmt.Sprintf(` data-line="%s"`, v)
	}
	return ""
}

func (r *htmlRenderer) wiki(w util.BufWriter, _ []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if entering {
		w.WriteString(r.wikiHTML(node.(*Wiki), ""))
	}
	return ast.WalkSkipChildren, nil
}

func (r *htmlRenderer) embedBlock(w util.BufWriter, _ []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if entering {
		n := node.(*EmbedBlock)
		w.WriteString(r.wikiHTML(n.Wiki, lineAttr(n)))
		w.WriteByte('\n')
	}
	return ast.WalkSkipChildren, nil
}

func (r *htmlRenderer) wikiHTML(n *Wiki, attrs string) string {
	a := anchor(n.Heading, n.Block)
	label := n.Alias
	if label == "" || (n.Embed && sizeRe.MatchString(label)) {
		label = n.raw()
		if n.Target == "" {
			label = strings.TrimPrefix(label, "#")
		}
	}
	if n.Target == "" && !n.Embed {
		return fmt.Sprintf(`<a class="wikilink" href="#%s">%s</a>`, esc(url.PathEscape(a)), esc(label))
	}
	ref, ok := r.st.r.Resolve(r.doc, n.Target, true)
	if n.Target == "" {
		ref, ok = Ref{Doc: r.doc}, true
	}
	if !ok {
		cls := "wikilink unresolved"
		if n.Embed {
			cls = "embed unresolved"
		}
		return fmt.Sprintf(`<span class="%s" title="%s does not exist"%s>%s</span>`, cls, esc(n.Target), attrs, esc(label))
	}
	link := func(cls string) string {
		if ref.Doc == "" {
			return fmt.Sprintf(`<a class="%s" href="%s" target="_blank">%s</a>`, cls, esc(ref.URL), esc(label))
		}
		data := ""
		if a != "" {
			data = fmt.Sprintf(` data-anchor="%s"`, esc(a))
		}
		return fmt.Sprintf(`<a class="%s" href="%s" data-doc="%s"%s>%s</a>`, cls, esc(docHref(ref.Doc, a)), esc(ref.Doc), data, esc(label))
	}
	if !n.Embed {
		return link("wikilink")
	}
	if ref.Doc == "" {
		return media(ref.URL, n.Target, n.Alias, attrs)
	}
	return fmt.Sprintf(`<div class="embed"%s><div class="embed-title">%s</div><div class="embed-body">%s</div></div>`,
		attrs, link("wikilink"), r.st.embed(ref.Doc, n.Heading, n.Block))
}

var sizeRe = regexp.MustCompile(`^(\d+)(?:x(\d+))?$`)

// media renders an embedded file.
func media(src, name, alias, attrs string) string {
	size := ""
	alt := name
	if m := sizeRe.FindStringSubmatch(alias); m != nil {
		size = fmt.Sprintf(` width="%s"`, m[1])
		if m[2] != "" {
			size += fmt.Sprintf(` height="%s"`, m[2])
		}
	} else if alias != "" {
		alt = alias
	}
	src = esc(src)
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".svg", ".webp", ".bmp", ".avif":
		return fmt.Sprintf(`<img src="%s" alt="%s"%s%s>`, src, esc(alt), size, attrs)
	case ".mp3", ".wav", ".ogg", ".m4a", ".flac":
		return fmt.Sprintf(`<audio controls src="%s"%s></audio>`, src, attrs)
	case ".mp4", ".webm", ".mov", ".mkv", ".ogv":
		return fmt.Sprintf(`<video controls src="%s"%s%s></video>`, src, size, attrs)
	case ".pdf":
		return fmt.Sprintf(`<iframe class="pdf" src="%s"%s%s></iframe>`, src, size, attrs)
	}
	return fmt.Sprintf(`<a class="wikilink" href="%s" target="_blank"%s>%s</a>`, src, attrs, esc(alt))
}

// embed renders the part of doc a link points to.
func (st *state) embed(doc, heading, block string) string {
	if len(st.stack) >= maxDepth {
		return `<p class="error">Embeds are nested too deep.</p>`
	}
	for _, d := range st.stack {
		if d == doc {
			return `<p class="error">The note embeds itself.</p>`
		}
	}
	text, ok := st.r.Text(doc)
	if !ok {
		return `<p class="error">Cannot read the note.</p>`
	}
	n := vault.Parse("embed.md", text)
	from, to, found := n.Section(heading, block)
	if !found {
		return fmt.Sprintf(`<p class="error">No %s.</p>`, esc(missing(heading, block)))
	}
	lines := strings.Split(text, "\n")
	return st.render(doc, strings.Join(lines[from:to], "\n"), false)
}

func missing(heading, block string) string {
	if block != "" {
		return "block ^" + block
	}
	return fmt.Sprintf("heading %q", heading)
}

func (r *htmlRenderer) tag(w util.BufWriter, _ []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if entering {
		fmt.Fprintf(w, `<span class="tag">#%s</span>`, esc(node.(*Tag).Name))
	}
	return ast.WalkSkipChildren, nil
}

func (r *htmlRenderer) blockID(w util.BufWriter, _ []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if entering {
		fmt.Fprintf(w, `<span class="block-id" id="^%s"></span>`, esc(node.(*BlockID).ID))
	}
	return ast.WalkSkipChildren, nil
}

func (r *htmlRenderer) math(w util.BufWriter, _ []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if entering {
		n := node.(*Math)
		cls := "math"
		if n.Display {
			cls += " display"
		}
		fmt.Fprintf(w, `<span class="%s">%s</span>`, cls, esc(n.TeX))
	}
	return ast.WalkSkipChildren, nil
}

func (r *htmlRenderer) mathBlock(w util.BufWriter, _ []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if entering {
		n := node.(*MathBlock)
		fmt.Fprintf(w, "<div class=\"math display\"%s>%s</div>\n", lineAttr(n), esc(strings.TrimSpace(n.TeX.String())))
	}
	return ast.WalkSkipChildren, nil
}

var calloutIcons = map[string]string{
	"note": "✎", "abstract": "≡", "summary": "≡", "tldr": "≡", "info": "ℹ", "todo": "☐",
	"tip": "✦", "hint": "✦", "important": "✦", "success": "✓", "check": "✓", "done": "✓",
	"question": "?", "help": "?", "faq": "?", "warning": "⚠", "caution": "⚠", "attention": "⚠",
	"failure": "✗", "fail": "✗", "missing": "✗", "danger": "⚡", "error": "⚡", "bug": "🐞",
	"example": "☰", "quote": "❝", "cite": "❝",
}

func (r *htmlRenderer) callout(w util.BufWriter, _ []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	n := node.(*Callout)
	tag := "div"
	if n.Fold != 0 {
		tag = "details"
	}
	if !entering {
		fmt.Fprintf(w, "</div></%s>\n", tag)
		return ast.WalkContinue, nil
	}
	title := n.Title
	if title == "" {
		title = strings.ToUpper(n.Variant[:1]) + n.Variant[1:]
	}
	icon := calloutIcons[n.Variant]
	if icon == "" {
		icon = "✎"
	}
	open := ""
	if n.Fold == '+' {
		open = " open"
	}
	titleTag := "div"
	if n.Fold != 0 {
		titleTag = "summary"
	}
	fmt.Fprintf(w, `<%s class="callout" data-callout="%s"%s%s><%s class="callout-title"><span class="callout-icon">%s</span>%s</%s><div class="callout-content">`,
		tag, esc(n.Variant), open, lineAttr(n), titleTag, icon, esc(title), titleTag)
	w.WriteByte('\n')
	return ast.WalkContinue, nil
}

func (r *htmlRenderer) fencedCode(w util.BufWriter, src []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkSkipChildren, nil
	}
	n := node.(*ast.FencedCodeBlock)
	var code bytes.Buffer
	for i := 0; i < n.Lines().Len(); i++ {
		seg := n.Lines().At(i)
		code.Write(seg.Value(src))
	}
	lang := strings.ToLower(string(n.Language(src)))
	body := esc(code.String())
	switch lang {
	case "mermaid":
		fmt.Fprintf(w, "<pre class=\"mermaid\"%s>%s</pre>\n", lineAttr(n), body)
	case "math":
		fmt.Fprintf(w, "<div class=\"math display\"%s>%s</div>\n", lineAttr(n), esc(strings.TrimSpace(code.String())))
	case "":
		fmt.Fprintf(w, "<pre%s><code>%s</code></pre>\n", lineAttr(n), body)
	default:
		fmt.Fprintf(w, "<pre%s><code class=\"language-%s\">%s</code></pre>\n", lineAttr(n), esc(lang), body)
	}
	return ast.WalkSkipChildren, nil
}
