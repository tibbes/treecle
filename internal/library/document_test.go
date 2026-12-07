package library

import (
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/tibbes/treecle/internal/outline"
)

// titles renders the tree shape using titles only, so tests can
// compare structure regardless of random ID assignment.
func titles(n *outline.Node) string {
	var parts []string
	var rec func(*outline.Node)
	rec = func(n *outline.Node) {
		s := n.Title
		if len(n.Children) > 0 {
			var kids []string
			for _, c := range n.Children {
				kids = append(kids, titles(c))
			}
			s += "(" + strings.Join(kids, " ") + ")"
		}
		parts = append(parts, s)
	}
	rec(n)
	return strings.Join(parts, " ")
}

func mustGet(t *testing.T, s *Document, id string) *outline.Node {
	t.Helper()
	n, _, _, err := s.Get(id, -1)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func idOf(t *testing.T, s *Document, title string) string {
	t.Helper()
	res, _ := s.Search(title, 0)
	for _, r := range res {
		if r.Title == title {
			return r.ID
		}
	}
	t.Fatalf("no node titled %q", title)
	return ""
}

func TestInsertMarkdown(t *testing.T) {
	s := newDocument()
	ids, err := s.InsertMarkdown(RootID, -1, "# Q\nbody\n## A\n# R")
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 {
		t.Fatalf("ids = %v", ids)
	}
	if _, err := s.InsertMarkdown(ids[0], 0, "Summary first.\n# A0\n### deep"); err != nil {
		t.Fatal(err)
	}
	root := mustGet(t, s, RootID)
	if got, want := titles(root), "(Q(A0(deep) A) R)"; got != want {
		t.Errorf("tree = %s, want %s", got, want)
	}
	if got := root.Children[0].Body; got != "body\n\nSummary first." {
		t.Errorf("body = %q", got)
	}
	if _, err := s.InsertMarkdown(RootID, -1, "# X {#abcd}"); !errors.Is(err, ErrInvalid) {
		t.Errorf("insert with id: err = %v", err)
	}
}

func TestReplace(t *testing.T) {
	s := newDocument()
	if _, err := s.InsertMarkdown(RootID, -1, "# Top\n## A\n### A1\n### A2\n## B\n### B1\n## C\n# Other"); err != nil {
		t.Fatal(err)
	}
	top, a, a1, b, c := idOf(t, s, "Top"), idOf(t, s, "A"), idOf(t, s, "A1"), idOf(t, s, "B"), idOf(t, s, "C")

	// The view an agent would see at depth 1: A and B are collapsed.
	md, _, err := s.Markdown(top, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(md, "## A {#"+a+" +2}") {
		t.Fatalf("view missing hidden count:\n%s", md)
	}

	// Rename Top, keep A collapsed, move A1 is not possible (it's hidden),
	// delete B (and B1), keep C with new body, add D with a child.
	edit := "# Top renamed {#" + top + "}\nnew top body\n" +
		"## D\n### D1\n" +
		"## C {#" + c + "}\nc body\n" +
		"## A {#" + a + " +2}\n"
	res, err := s.Replace(top, edit)
	if err != nil {
		t.Fatal(err)
	}
	if res != (ReplaceResult{Created: 2, Updated: 2, Deleted: 2}) {
		t.Errorf("result = %+v", res)
	}
	root := mustGet(t, s, RootID)
	if got, want := titles(root), "(Top renamed(D(D1) C A(A1 A2)) Other)"; got != want {
		t.Errorf("tree = %s, want %s", got, want)
	}
	if _, err := s.lookup(b); err == nil {
		t.Error("B still exists")
	}

	// Move a node within the subtree via Replace.
	edit = "# Top renamed\n## A {#" + a + "}\n### A1 {#" + a1 + "}\n#### C {#" + c + "}\n"
	if _, err := s.Replace(top, edit); err != nil {
		t.Fatal(err)
	}
	if got, want := titles(mustGet(t, s, top)), "Top renamed(A(A1(C)))"; got != want {
		t.Errorf("tree = %s, want %s", got, want)
	}

	bad := []string{
		"# Two\n# Roots",
		"# Wrong {#zzzz}",
		"# T\n## X {#" + idOf(t, s, "Other") + "}",
		"# T\n## A {#" + a + "}\n## A {#" + a + "}",
		"# T\n## A {#" + a + " +1}\n### child",
		"# T\n## A {#" + a + " +1}\n## C {#" + c + "}",
		"# T\n## New {+3}",
	}
	for _, md := range bad {
		if _, err := s.Replace(top, md); !errors.Is(err, ErrInvalid) {
			t.Errorf("Replace(%q): err = %v, want ErrInvalid", md, err)
		}
	}
}

func TestMoveCycle(t *testing.T) {
	s := newDocument()
	ids, _ := s.InsertMarkdown(RootID, -1, "# A\n## B")
	b := idOf(t, s, "B")
	if err := s.Move(ids[0], b, -1); !errors.Is(err, ErrInvalid) {
		t.Errorf("err = %v", err)
	}
	if err := s.Move(b, RootID, 0); err != nil {
		t.Fatal(err)
	}
	if got := titles(mustGet(t, s, RootID)); got != "(B A)" {
		t.Errorf("tree = %s", got)
	}
}

func TestPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.md")
	if err := os.WriteFile(path, []byte("pre\n# A {#same}\n# B {#same +2}\n# C\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := openDocument(path)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	mustGet(t, s, RootID).Walk(func(n *outline.Node) bool {
		ids[n.ID] = true
		if n.Hidden != 0 {
			t.Errorf("%q: hidden %d", n.Title, n.Hidden)
		}
		return true
	})
	if len(ids) != 4 || ids["same"] { // root "" + 3 new, unique IDs
		t.Errorf("ids = %v", ids)
	}
	if err := s.Update(idOf(t, s, "C"), nil, ptr("c body")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "pre\n\n# A\n\n# B\n\n# C\n\nc body\n"; string(data) != want {
		t.Errorf("file = %q, want %q", data, want)
	}
	s2, err := openDocument(path)
	if err != nil {
		t.Fatal(err)
	}
	m1, _, _ := s.Markdown(RootID, -1)
	m2, _, _ := s2.Markdown(RootID, -1)
	strip := regexp.MustCompile(` \{#[a-z0-9]+\}`)
	if strip.ReplaceAllString(m1, "") != strip.ReplaceAllString(m2, "") {
		t.Errorf("reloaded tree differs:\n%s\n---\n%s", m1, m2)
	}
}

func ptr[T any](v T) *T { return &v }

// TestRandomOps applies random operations and checks the document's
// invariants after each one.
func TestRandomOps(t *testing.T) {
	for seed := range uint64(50) {
		r := rand.New(rand.NewPCG(seed, 1))
		s := newDocument()
		var all []string
		pick := func() string {
			if len(all) == 0 || r.IntN(5) == 0 {
				return RootID
			}
			return all[r.IntN(len(all))]
		}
		for range 200 {
			switch r.IntN(6) {
			case 0, 1:
				s.InsertMarkdown(pick(), r.IntN(4)-1, "# n\nbody\n## m\n")
			case 2:
				s.Move(pick(), pick(), r.IntN(4)-1)
			case 3:
				if id := pick(); id != RootID && r.IntN(3) == 0 {
					s.Delete(id)
				}
			case 4:
				s.Update(pick(), nil, ptr("# x\n```"))
			case 5:
				id := pick()
				md, _, err := s.Markdown(id, r.IntN(3))
				if err == nil {
					if _, err := s.Replace(id, md); err != nil {
						t.Fatalf("seed %d: replacing with own view failed: %v\n%s", seed, err, md)
					}
				}
			}
			checkInvariants(t, s)
			all = all[:0]
			for id := range s.byID {
				all = append(all, id)
			}
		}
	}
}

func checkInvariants(t *testing.T, s *Document) {
	t.Helper()
	seen := map[string]bool{}
	count := 0
	s.root.Walk(func(n *outline.Node) bool {
		if n == s.root {
			return true
		}
		count++
		if !outline.ValidID(n.ID) || seen[n.ID] {
			t.Fatalf("bad or duplicate id %q", n.ID)
		}
		seen[n.ID] = true
		if s.byID[n.ID] != n {
			t.Fatalf("index wrong for %q", n.ID)
		}
		if err := outline.ValidBody(n.Body); err != nil {
			t.Fatalf("invalid body: %v", err)
		}
		if n.Hidden != 0 {
			t.Fatalf("node in the document has Hidden")
		}
		return true
	})
	if count != len(s.byID) {
		t.Fatalf("index has %d entries, tree has %d", len(s.byID), count)
	}
	if back := outline.Parse(outline.Format(s.root)); !outline.Equal(back, s.root) {
		t.Fatalf("document does not round-trip through markdown")
	}
}
