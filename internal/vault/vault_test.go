package vault

import (
	"reflect"
	"sort"
	"testing"
)

func load(t *testing.T) *Vault {
	t.Helper()
	v := New("../../testdata/vault")
	if err := v.Load(); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestParseLinks(t *testing.T) {
	n := Parse("x.md", "see [[a/b#H|alias]] and ![[img.png]] [[#local]] [[c#^blk]] [t](../d.md#Sec%20Two) [w](https://x.y)")
	type got struct {
		Target, Heading, Block, Alias string
		Embed, Wiki                   bool
	}
	var links []got
	for _, l := range n.Links {
		links = append(links, got{l.Target, l.Heading, l.Block, l.Alias, l.Embed, l.Wiki})
	}
	want := []got{
		{"a/b", "H", "", "alias", false, true},
		{"img.png", "", "", "", true, true},
		{"", "local", "", "", false, true},
		{"c", "", "blk", "", false, true},
		{"../d.md", "Sec Two", "", "t", false, false},
	}
	if !reflect.DeepEqual(links, want) {
		t.Fatalf("links:\n got %+v\nwant %+v", links, want)
	}
	if r := n.Links[0].TargetRange; r.Start.Char != 6 || r.End.Char != 9 {
		t.Errorf("target range %+v", r)
	}
}

func TestParseUTF16(t *testing.T) {
	n := Parse("x.md", "привет 🙂 [[Заметка]]")
	if r := n.Links[0].Range; r.Start.Char != 10 || r.End.Char != 21 {
		t.Errorf("range %+v", r)
	}
}

func TestParseSkipsCode(t *testing.T) {
	v := load(t)
	n := v.Note("Ideas.md")
	if len(n.Links) != 0 {
		t.Errorf("links in code: %+v", n.Links)
	}
	var tags []string
	for _, tg := range n.Tags {
		tags = append(tags, tg.Name)
	}
	if !reflect.DeepEqual(tags, []string{"idea/graph"}) {
		t.Errorf("tags %v", tags)
	}
	if len(n.Blocks) != 1 || n.Blocks[0].ID != "b1" {
		t.Errorf("blocks %+v", n.Blocks)
	}
}

func TestFrontMatter(t *testing.T) {
	v := load(t)
	idx := v.Note("index.md")
	if !reflect.DeepEqual(idx.Aliases, []string{"Home", "Start"}) {
		t.Errorf("aliases %v", idx.Aliases)
	}
	var tags []string
	for _, tg := range v.Note("projects/klupko.md").Tags {
		tags = append(tags, tg.Name)
	}
	if !reflect.DeepEqual(tags, []string{"project", "lsp"}) {
		t.Errorf("tags %v", tags)
	}
}

func TestResolve(t *testing.T) {
	v := load(t)
	cases := map[string]string{
		"Ideas":               "Ideas.md",
		"ideas":               "Ideas.md",
		"Ideas.md":            "Ideas.md",
		"klupko":              "projects/klupko.md",
		"projects/klupko":     "projects/klupko.md",
		"diagram.png":         "attachments/diagram.png",
		"daily/2026-12-12.md": "daily/2026-12-12.md",
		"Does not exist":      "",
		"jects/klupko":        "",
	}
	for target, want := range cases {
		if got := v.Resolve("index.md", target).Rel; got != want {
			t.Errorf("Resolve(%q) = %q, want %q", target, got, want)
		}
	}
	if got := v.Resolve("projects/klupko.md", "../index.md").Rel; got != "index.md" {
		t.Errorf("relative: %q", got)
	}
}

func TestAmbiguous(t *testing.T) {
	v := load(t)
	v.Set("archive/Ideas.md", "old")
	r := v.Resolve("index.md", "Ideas")
	if r.Rel != "Ideas.md" || len(r.Ambiguous) != 2 {
		t.Errorf("%+v", r)
	}
	if got := v.LinkText("archive/Ideas.md"); got != "archive/Ideas" {
		t.Errorf("LinkText %q", got)
	}
	v.Remove("archive/Ideas.md")
	if r := v.Resolve("index.md", "Ideas"); len(r.Ambiguous) != 0 {
		t.Errorf("after remove %+v", r)
	}
}

func TestBacklinks(t *testing.T) {
	v := load(t)
	var from []string
	for _, b := range v.Backlinks("Ideas.md") {
		from = append(from, b.From)
	}
	sort.Strings(from)
	want := []string{"index.md", "index.md", "index.md", "projects/klupko.md"}
	if !reflect.DeepEqual(from, want) {
		t.Errorf("backlinks %v", from)
	}
}

func TestFindHeading(t *testing.T) {
	v := load(t)
	if _, ok := v.Note("Ideas.md").FindHeading("graph  VIEW"); !ok {
		t.Error("heading not found")
	}
}
