package outline

import (
	"math/rand/v2"
	"strings"
	"testing"
)

// dump renders a tree in an unambiguous debugging form.
func dump(n *Node) string {
	var b strings.Builder
	var rec func(*Node, int)
	rec = func(n *Node, d int) {
		b.WriteString(strings.Repeat("  ", d))
		b.WriteString(strings.Join([]string{"id=" + quote(n.ID), "title=" + quote(n.Title), "body=" + quote(n.Body)}, " "))
		if n.Hidden > 0 {
			b.WriteString(" hidden=" + string(rune('0'+n.Hidden%10)))
		}
		b.WriteByte('\n')
		for _, c := range n.Children {
			rec(c, d+1)
		}
	}
	rec(n, 0)
	return b.String()
}

func quote(s string) string { return "\"" + strings.ReplaceAll(s, "\n", `\n`) + "\"" }

func TestParseExample(t *testing.T) {
	src := "Preamble text.\n\n" +
		"# Why is the build slow? {#k3f9}\n\n" +
		"Started after the upgrade.\n\n" +
		"## Hypothesis: cache misses {#a71c}\n" +
		"Hit rate dropped.\n\n" +
		"```sh\n# not a heading\n```\n\n" +
		"## Hypothesis: lint {#p0x2 +4}\n" +
		"#### Skipped a level\n" +
		"# Second root\n" +
		"#hashtag is body\n"
	got := Parse(src)
	want := &Node{
		Body: "Preamble text.",
		Children: []*Node{
			{ID: "k3f9", Title: "Why is the build slow?", Body: "Started after the upgrade.", Children: []*Node{
				{ID: "a71c", Title: "Hypothesis: cache misses", Body: "Hit rate dropped.\n\n```sh\n# not a heading\n```"},
				{ID: "p0x2", Title: "Hypothesis: lint", Hidden: 4, Children: []*Node{
					{Title: "Skipped a level"},
				}},
			}},
			{Title: "Second root", Body: "#hashtag is body"},
		},
	}
	if !Equal(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", dump(got), dump(want))
	}
}

func TestFormatExample(t *testing.T) {
	doc := &Node{Children: []*Node{
		{ID: "a1", Title: "Question", Body: "Some *rich* text.", Children: []*Node{
			{ID: "b2", Title: "Answer", Hidden: 3},
			{Title: "New"},
		}},
		{Title: "Ends {#weird}"},
		{ID: "c3"},
	}}
	want := "# Question {#a1}\n\nSome *rich* text.\n\n## Answer {#b2 +3}\n\n## New\n\n# Ends {#weird} {}\n\n# {#c3}\n"
	if got := Format(doc); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if back := Parse(want); !Equal(back, doc) {
		t.Errorf("round trip:\n%s\nwant:\n%s", dump(back), dump(doc))
	}
}

func TestParseAttrs(t *testing.T) {
	tests := []struct {
		in, title, id string
		hidden        int
	}{
		{"Plain", "Plain", "", 0},
		{"T {#abc}", "T", "abc", 0},
		{"T {+12 #abc}", "T", "abc", 12},
		{"T {+12}", "T", "", 12},
		{"T {}", "T", "", 0},
		{"{#abc}", "", "abc", 0},
		{"T{#abc}", "T{#abc}", "", 0},     // needs whitespace before
		{"T {#ABC}", "T {#ABC}", "", 0},   // invalid id
		{"T {+0}", "T {+0}", "", 0},       // invalid count
		{"T {#a #b}", "T {#a #b}", "", 0}, // two ids
		{"T {.cls}", "T {.cls}", "", 0},
		{"T {#a} {#b}", "T {#a}", "b", 0},
		{"T {+99999999999}", "T {+99999999999}", "", 0},
	}
	for _, tt := range tests {
		title, id, hidden, _ := parseAttrs(tt.in)
		if title != tt.title || id != tt.id || hidden != tt.hidden {
			t.Errorf("parseAttrs(%q) = %q, %q, %d; want %q, %q, %d", tt.in, title, id, hidden, tt.title, tt.id, tt.hidden)
		}
	}
}

func TestFences(t *testing.T) {
	tests := []struct {
		name, src string
		headings  int
	}{
		{"backtick", "```\n# x\n```\n# y", 1},
		{"tilde", "~~~~\n# x\n~~~\n# y\n~~~~\n# z", 1},
		{"longer close", "```\n# x\n`````\n# y", 1},
		{"close with text is not close", "```\n# x\n``` foo\n# y\n```\n# z", 1},
		{"backtick info with backtick", "``` a`b\n# x", 1},
		{"indented fence", "- item\n\n      ```\n# x\n      ```\n# y", 1},
		{"unclosed", "# a\n```\n# b", 1},
		{"two backticks", "``\n# x", 1},
	}
	for _, tt := range tests {
		n := 0
		Parse(tt.src).Walk(func(*Node) bool { n++; return true })
		if n-1 != tt.headings {
			t.Errorf("%s: got %d headings, want %d", tt.name, n-1, tt.headings)
		}
	}
	if got := Parse("# a\n```\n# b").Children[0].Body; got != "```\n# b\n```" {
		t.Errorf("unclosed fence body = %q", got)
	}
}

func TestNormalizeBody(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", ""},
		{"\n\n  \nx\r\ny\n\n", "x\ny"},
		{"# heading\nok", `\# heading` + "\nok"},
		{"```\n# in fence", "```\n# in fence\n```"},
		{"a\n\n  b  ", "a\n\n  b  "},
	}
	for _, tt := range tests {
		got := NormalizeBody(tt.in)
		if got != tt.want {
			t.Errorf("NormalizeBody(%q) = %q, want %q", tt.in, got, tt.want)
		}
		if err := ValidBody(got); err != nil {
			t.Errorf("NormalizeBody(%q) not valid: %v", tt.in, err)
		}
	}
}

// randomTree generates a random valid tree. The alphabets are chosen to
// exercise the format's special characters.
func randomTree(r *rand.Rand) *Node {
	titleChars := []string{"a", "b", " ", "\t", "#", "{", "}", "+", "1", "0", "`", "~", "\\", "é"}
	lineParts := []string{"", " ", "x", "# ", "#", "```", "~~~", "````", "  ```", "{#ab}", "\\#", "\t", "- ", "> "}
	ids := map[string]bool{}
	randStr := func(parts []string, max int) string {
		var b strings.Builder
		for range r.IntN(max + 1) {
			b.WriteString(parts[r.IntN(len(parts))])
		}
		return b.String()
	}
	var gen func(depth int) *Node
	gen = func(depth int) *Node {
		n := &Node{Title: NormalizeTitle(randStr(titleChars, 8))}
		if r.IntN(3) > 0 {
			for {
				id := randStr([]string{"a", "b", "c", "0", "1"}, 4)
				if id != "" && !ids[id] {
					ids[id] = true
					n.ID = id
					break
				}
			}
		}
		var lines []string
		for range r.IntN(5) {
			lines = append(lines, randStr(lineParts, 3))
		}
		n.Body = NormalizeBody(strings.Join(lines, "\n"))
		if depth < 5 && r.IntN(2) == 0 {
			for range r.IntN(4) {
				n.Children = append(n.Children, gen(depth+1))
			}
		} else if r.IntN(4) == 0 {
			n.Hidden = 1 + r.IntN(20)
		}
		return n
	}
	root := gen(0)
	root.ID, root.Title, root.Hidden = "", "", 0
	return root
}

func checkTreeRoundTrip(t *testing.T, doc *Node) {
	t.Helper()
	md := Format(doc)
	back := Parse(md)
	if !Equal(back, doc) {
		t.Fatalf("round trip failed\nmarkdown:\n%s\ngot:\n%s\nwant:\n%s", md, dump(back), dump(doc))
	}
}

func TestRandomTreeRoundTrip(t *testing.T) {
	for seed := range uint64(2000) {
		checkTreeRoundTrip(t, randomTree(rand.New(rand.NewPCG(seed, 0))))
	}
}

func FuzzTreeRoundTrip(f *testing.F) {
	f.Add(uint64(0), uint64(0))
	f.Fuzz(func(t *testing.T, a, b uint64) {
		checkTreeRoundTrip(t, randomTree(rand.New(rand.NewPCG(a, b))))
	})
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{
		"", "# a", "pre\n# a {#x +3}\n## b\nbody\n```\n# c\n```\n",
		"### deep\n# shallow", "# {} {}", "~~~\n# x", "#\n#\t{#a}\n", "\r\n# a\r\nb\r",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		doc := Parse(src)
		doc.Walk(func(n *Node) bool {
			if err := ValidBody(n.Body); err != nil {
				t.Fatalf("Parse produced invalid body %q: %v", n.Body, err)
			}
			if err := ValidTitle(n.Title); err != nil {
				t.Fatalf("Parse produced invalid title %q: %v", n.Title, err)
			}
			if n.ID != "" && !ValidID(n.ID) {
				t.Fatalf("Parse produced invalid id %q", n.ID)
			}
			return true
		})
		md := Format(doc)
		back := Parse(md)
		if !Equal(back, doc) {
			t.Fatalf("not idempotent\ninput: %q\nformatted: %q\nfirst:\n%s\nsecond:\n%s", src, md, dump(doc), dump(back))
		}
		if md2 := Format(back); md2 != md {
			t.Fatalf("format not stable:\n%q\n%q", md, md2)
		}
	})
}

func FuzzNormalize(f *testing.F) {
	f.Add("# x\n```\n", "  title {#a} ")
	f.Fuzz(func(t *testing.T, body, title string) {
		nb := NormalizeBody(body)
		if err := ValidBody(nb); err != nil {
			t.Fatalf("NormalizeBody(%q) = %q, invalid: %v", body, nb, err)
		}
		if NormalizeBody(nb) != nb {
			t.Fatalf("NormalizeBody not idempotent on %q", nb)
		}
		nt := NormalizeTitle(title)
		if err := ValidTitle(nt); err != nil {
			t.Fatalf("NormalizeTitle(%q) = %q, invalid: %v", title, nt, err)
		}
		checkTreeRoundTrip(t, &Node{Body: nb, Children: []*Node{{Title: nt, Body: nb}, {ID: "x", Title: nt}}})
	})
}
