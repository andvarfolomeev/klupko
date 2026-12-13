package render

import (
	"strings"
	"testing"
)

type fakeResolver map[string]string // doc -> text; "img:" docs are files

func (f fakeResolver) Resolve(_, target string, _ bool) (Ref, bool) {
	if strings.HasSuffix(target, ".png") {
		return Ref{URL: "file?path=" + target}, true
	}
	doc := "file:///v/" + strings.TrimSuffix(target, ".md") + ".md"
	if _, ok := f[doc]; ok {
		return Ref{Doc: doc}, true
	}
	return Ref{}, false
}

func (f fakeResolver) Text(doc string) (string, bool) {
	t, ok := f[doc]
	return t, ok
}

const self = "file:///v/self.md"

func render(t *testing.T, src string, docs fakeResolver) string {
	t.Helper()
	if docs == nil {
		docs = fakeResolver{}
	}
	docs[self] = src
	return Render(self, src, docs, Options{})
}

func expect(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("missing %q in\n%s", w, out)
		}
	}
}

func reject(t *testing.T, out string, bad ...string) {
	t.Helper()
	for _, b := range bad {
		if strings.Contains(out, b) {
			t.Errorf("unexpected %q in\n%s", b, out)
		}
	}
}

func TestWikilinks(t *testing.T) {
	out := render(t, "See [[other#Some Heading|alias]], [[other#^blk]], [[missing]] and [[#Local]].\n", fakeResolver{"file:///v/other.md": "x"})
	expect(t, out,
		`<a class="wikilink" href="?doc=file%3A%2F%2F%2Fv%2Fother.md#some-heading" data-doc="file:///v/other.md" data-anchor="some-heading">alias</a>`,
		`data-anchor="^blk">other#^blk</a>`,
		`<span class="wikilink unresolved" title="missing does not exist">missing</span>`,
		`<a class="wikilink" href="#local">Local</a>`,
	)
}

func TestEmbeds(t *testing.T) {
	docs := fakeResolver{"file:///v/other.md": "---\ntags: [a]\n---\n# Top\nintro\n## Part\nbody ^b1\n\nnext\n# Other\n"}
	out := render(t, "![[other#Part]]\n\nText ![[pic.png|200]] inline.\n\n![[other#^b1]]\n\n![[self]]\n", docs)
	expect(t, out,
		`<div class="embed" data-line="0"><div class="embed-title"><a class="wikilink"`,
		`<h2 id="part">Part</h2>`,
		`<img src="file?path=pic.png" alt="pic.png" width="200">`,
		`<span class="block-id" id="^b1"></span>`,
		`The note embeds itself.`,
	)
	reject(t, out, "Other</h1>", "tags:")
}

func TestTagsMathCallouts(t *testing.T) {
	src := "Tags #one and C#sharp, (#two).\n\nPrice $5 and $6.\n\nMath $a_b^2$ and $$x$$.\n\n$$\n\\int_0^1 x\\,dx\n$$\n\n> [!warning]- Careful *now*\n> body #inner\n> more\n\n> plain quote\n"
	out := render(t, src, nil)
	expect(t, out,
		`<span class="tag">#one</span>`, `<span class="tag">#two</span>`, `C#sharp`,
		`Price $5 and $6`, `<span class="math">a_b^2</span>`, `<span class="math display">x</span>`,
		`<div class="math display" data-line="6">\int_0^1 x\,dx</div>`,
		`<details class="callout" data-callout="warning" data-line="10"><summary class="callout-title"><span class="callout-icon">⚠</span>Careful *now*</summary>`,
		`<span class="tag">#inner</span>`,
		`<blockquote data-line="14">`,
	)
	reject(t, out, "[!warning]")
}

func TestCodeMermaidAndHTML(t *testing.T) {
	src := "# Title\n\n```mermaid\ngraph TD\n  A-->B\n```\n\n```go\nx := 1 < 2\n```\n\n<script>alert(1)</script>\n\n[x](javascript:alert(1)) [y](other.md#Some%20Heading) [z](https://example.com)\n\n- [ ] task\n- item\n"
	out := render(t, src, fakeResolver{"file:///v/other.md": ""})
	expect(t, out,
		`<h1 id="title" data-line="0">Title</h1>`,
		"<pre class=\"mermaid\" data-line=\"2\">graph TD\n  A--&gt;B\n</pre>",
		`<code class="language-go">x := 1 &lt; 2`,
		`href="?doc=file%3A%2F%2F%2Fv%2Fother.md#some-heading" data-doc="file:///v/other.md"`,
		`href="https://example.com"`,
		`<li data-line="15"><input`,
	)
	reject(t, out, "<script>", `href="javascript`)
}

func TestFrontMatterKeepsLines(t *testing.T) {
	out := render(t, "---\ntitle: Hello\ntags:\n  - a\n  - b\n---\n# H\n", nil)
	expect(t, out, `<tr><th>title</th><td>Hello</td></tr>`, `<td>a, b</td>`, `<h1 id="h" data-line="6">H</h1>`)
}

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{"Some Heading": "some-heading", "  Ünïcode — test_2 ": "ünïcode-test-2", "a--b": "a-b", "Заголовок 1": "заголовок-1"} {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
}
