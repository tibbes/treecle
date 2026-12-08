package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tibbes/treecle/internal/actions"
	"github.com/tibbes/treecle/internal/library"
	"github.com/tibbes/treecle/internal/outline"
	"github.com/tibbes/treecle/internal/rpc"
)

// harness drives the model synchronously against a real server.
type harness struct {
	t  *testing.T
	m  *model
	st *library.Document
}

func newHarness(t *testing.T) *harness { return newHarnessWith(t, "") }

// newHarnessWith starts the TUI on an outline with the given Markdown.
func newHarnessWith(t *testing.T, md string) *harness {
	dir, err := os.MkdirTemp("", "tc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")
	l, err := rpc.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	lib := library.New()
	doc := filepath.Join(dir, "outline.md")
	st, release, err := lib.Open(doc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	if md != "" {
		if _, err := st.InsertMarkdown(library.RootID, -1, md); err != nil {
			t.Fatal(err)
		}
	}
	g := rpc.NewServer(lib, actions.NewRunner(dir, nil, nil))
	go g.Serve(l)
	t.Cleanup(g.Stop)
	c, closeFn, err := rpc.Dial(sock, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeFn() })
	h := &harness{t: t, m: newModel(c, st.Path()), st: st}
	h.send(tea.WindowSizeMsg{Width: 100, Height: 20})
	h.send(h.m.fetch())
	return h
}

var cmdType = reflect.TypeOf(tea.Cmd(nil))

// send delivers msg and runs resulting commands to completion, ignoring
// cursor blinking and commands that block (like waiting for changes).
func (h *harness) send(msg tea.Msg) {
	h.t.Helper()
	if msg == nil || strings.Contains(fmt.Sprintf("%T", msg), "cursor.") {
		return
	}
	if v := reflect.ValueOf(msg); v.Kind() == reflect.Slice && v.Type().Elem() == cmdType {
		for i := range v.Len() {
			h.run(v.Index(i).Interface().(tea.Cmd))
		}
		return
	}
	if e, ok := msg.(errMsg); ok {
		h.t.Fatalf("error: %v", e.err)
	}
	_, cmd := h.m.Update(msg)
	h.run(cmd)
}

func (h *harness) run(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	ch := make(chan tea.Msg, 1)
	go func() { ch <- cmd() }()
	select {
	case msg := <-ch:
		h.send(msg)
	case <-time.After(50 * time.Millisecond):
	}
}

// keys sends key presses. Named keys are written in angle brackets.
func (h *harness) keys(s string) {
	h.t.Helper()
	named := map[string]tea.Key{
		"enter": {Code: tea.KeyEnter}, "esc": {Code: tea.KeyEscape}, "tab": {Code: tea.KeyTab},
		"s-tab": {Code: tea.KeyTab, Mod: tea.ModShift}, "space": {Code: tea.KeySpace, Text: " "},
		"up": {Code: tea.KeyUp}, "down": {Code: tea.KeyDown}, "bs": {Code: tea.KeyBackspace},
	}
	for s != "" {
		var k tea.Key
		if strings.HasPrefix(s, "<") {
			end := strings.IndexByte(s, '>')
			k = named[s[1:end]]
			s = s[end+1:]
		} else {
			r := []rune(s)[0]
			k = tea.Key{Code: r, Text: string(r)}
			s = s[len(string(r)):]
		}
		h.send(tea.KeyPressMsg(k))
		h.send(h.m.fetch()) // stand-in for the watch stream
	}
}

func (h *harness) tree() string {
	n, _, _, err := h.st.Get("", -1)
	if err != nil {
		h.t.Fatal(err)
	}
	var rec func(*outline.Node) string
	rec = func(n *outline.Node) string {
		var parts []string
		for _, c := range n.Children {
			s := c.Title
			if len(c.Children) > 0 {
				s += "(" + rec(c) + ")"
			}
			parts = append(parts, s)
		}
		return strings.Join(parts, " ")
	}
	return rec(n)
}

func (h *harness) screen() string { return ansi.Strip(h.m.View().Content) }

func (h *harness) expect(want string) {
	h.t.Helper()
	if got := h.tree(); got != want {
		h.t.Fatalf("tree = %q, want %q\nscreen:\n%s", got, want, h.screen())
	}
}

func TestOutlining(t *testing.T) {
	h := newHarness(t)
	if !strings.Contains(h.screen(), "Empty outline") {
		t.Fatalf("screen:\n%s", h.screen())
	}

	// Rapid entry: Enter saves and starts a sibling; Tab indents while editing.
	h.keys("<enter>Fruit<enter>Apple<tab><enter>Pear<enter><esc>")
	h.expect("Fruit(Apple Pear)")
	if h.m.mode != modeNormal {
		t.Fatalf("mode = %v", h.m.mode)
	}

	h.keys("<s-tab>") // outdent Pear
	h.expect("Fruit(Apple) Pear")
	h.keys("<tab>K") // indent back, then move above Apple
	h.expect("Fruit(Pear Apple)")

	h.keys("a") // new child of Pear (selected)
	h.keys("Williams<esc>")
	h.expect("Fruit(Pear(Williams) Apple)")

	h.keys("gjZ") // fold Pear's subtree, then all of Fruit's: both are folded
	h.keys("kZ")
	if s := h.screen(); !strings.Contains(s, "▸ Fruit (3)") {
		t.Fatalf("recursive fold failed:\n%s", s)
	}
	h.keys("Z") // unfold everything, including Pear
	if s := h.screen(); !strings.Contains(s, "Williams") {
		t.Fatalf("recursive unfold failed:\n%s", s)
	}

	h.keys("g<space>") // to Fruit, collapse
	if s := h.screen(); !strings.Contains(s, "▸ Fruit (3)") || strings.Contains(s, "Apple") {
		t.Fatalf("collapse failed:\n%s", s)
	}
	h.keys("<space>jj") // expand, down to Williams
	if n := h.m.selected(); n.Title != "Williams" {
		t.Fatalf("selected %q", n.Title)
	}

	h.keys("ePerry<enter>") // edit title: cursor at end
	h.expect("Fruit(Pear(WilliamsPerry) Apple)")

	h.keys("bLine one<esc>")
	if n := h.m.selected(); n.Body != "Line one" {
		t.Fatalf("body = %q", n.Body)
	}
	if !strings.Contains(h.screen(), "Fruit › Pear") {
		t.Fatalf("breadcrumb missing:\n%s", h.screen())
	}

	h.keys("gx") // Fruit has children: asks first
	if h.m.mode != modeConfirmDelete {
		t.Fatal("no confirmation")
	}
	h.keys("n")
	h.expect("Fruit(Pear(WilliamsPerry) Apple)")
	h.keys("xy")
	h.expect("")
}

func TestExternalChange(t *testing.T) {
	h := newHarness(t)
	if _, err := h.st.InsertMarkdown("", -1, "# From an agent\n## Detail"); err != nil {
		t.Fatal(err)
	}
	h.send(h.m.fetch())
	if s := h.screen(); !strings.Contains(s, "▾ From an agent") || !strings.Contains(s, "• Detail") {
		t.Fatalf("screen:\n%s", s)
	}
}

func TestPendingInsertSurvivesStaleTree(t *testing.T) {
	h := newHarness(t)
	stale := h.m.fetch() // a fetch that started before the insert
	h.keys("<enter>")
	if h.m.mode != modeEditTitle {
		t.Fatal("not editing")
	}
	id := h.m.editID
	// Simulate a node inserted but not yet visible, and a stale tree arriving.
	h.m.editPending = true
	h.m.version = 0
	h.send(stale)
	if h.m.mode != modeEditTitle || h.m.selID != id {
		t.Fatalf("stale tree ended the edit: mode=%v sel=%q want %q", h.m.mode, h.m.selID, id)
	}
}

func TestRestartedServerKeepsFoldsAndSelection(t *testing.T) {
	h := newHarness(t)
	if _, err := h.st.InsertMarkdown("", -1, "# A\n## A1\n# B\n## B1\n### B1a\n## B2"); err != nil {
		t.Fatal(err)
	}
	h.send(h.m.fetch())
	h.keys("g<space>jj<space>") // fold A, then select and fold B1
	if n := h.m.selected(); n.Title != "B1" {
		t.Fatalf("selected %q", n.Title)
	}

	// A restarted server sends the same tree with new IDs.
	root := h.m.root.Clone()
	i := 0
	root.Walk(func(n *outline.Node) bool {
		if n != root {
			n.ID = fmt.Sprintf("new%d", i)
			i++
		}
		return true
	})
	h.m.reconnected = true
	h.send(treeMsg{root: root, version: 1})

	if n := h.m.selected(); n == nil || n.Title != "B1" || !strings.HasPrefix(n.ID, "new") {
		t.Fatalf("selected %+v", n)
	}
	if s := h.screen(); !strings.Contains(s, "▸ A") || !strings.Contains(s, "▸ B1") || !strings.Contains(s, "B2") {
		t.Fatalf("folds lost:\n%s", s)
	}
}

func TestStartsCollapsed(t *testing.T) {
	h := newHarnessWith(t, "# A\n## A1\n### A1a\n# B")
	if s := h.screen(); !strings.Contains(s, "▸ A") || strings.Contains(s, "A1") || !strings.Contains(s, "B") {
		t.Fatalf("not collapsed:\n%s", s)
	}
	h.keys("gl") // expanding A shows A1, itself collapsed
	if s := h.screen(); !strings.Contains(s, "▸ A1") || strings.Contains(s, "A1a") {
		t.Fatalf("A1 not collapsed:\n%s", s)
	}
}

func TestSearch(t *testing.T) {
	h := newHarnessWith(t, "# Fruit\n## Apple\nCrisp and red.\n## Pear\n# Veg\n## Leek\n### Red leek\n# Notes")
	sel := func(want string) {
		t.Helper()
		if n := h.m.selected(); n == nil || n.Title != want {
			t.Fatalf("selected %+v, want %q\n%s", n, want, h.screen())
		}
	}
	h.keys("G/red") // from Notes; matches Apple (by its text) and Red leek
	s := h.screen()
	for _, want := range []string{"Fruit", "Apple", "Veg", "Leek", "Red leek", "2 matches"} {
		if !strings.Contains(s, want) {
			t.Fatalf("%q missing:\n%s", want, s)
		}
	}
	if strings.Contains(s, "Pear") || strings.Contains(s, "• Notes") {
		t.Fatalf("non-matches shown:\n%s", s)
	}
	sel("Apple")
	h.keys("<down>") // skips the ancestors Veg and Leek
	sel("Red leek")
	h.keys("<down><up>")
	sel("Apple")
	h.keys("<down><enter>") // back to the outline, unfolded just to Red leek
	sel("Red leek")
	if s := h.screen(); !strings.Contains(s, "▸ Fruit") || !strings.Contains(s, "▾ Leek") {
		t.Fatalf("folds not restored:\n%s", s)
	}

	h.keys("n") // wraps round to Apple
	sel("Apple")
	if !strings.Contains(h.screen(), "/red: 1 of 2") {
		t.Fatalf("no count:\n%s", h.screen())
	}
	h.keys("N")
	sel("Red leek")

	h.keys("/zzz")
	if !strings.Contains(h.screen(), "No matches.") {
		t.Fatalf("screen:\n%s", h.screen())
	}
	h.keys("<bs><bs><bs>") // an empty query shows the outline again
	sel("Red leek")
	h.keys("eek<space>apple<esc>") // nothing matches "eek apple"; Esc goes back
	sel("Red leek")
	if h.m.mode != modeNormal || h.m.lastQuery != "red" {
		t.Fatalf("mode %v, last query %q", h.m.mode, h.m.lastQuery)
	}

	h.keys("/leek red<enter>") // all words, in any order
	sel("Red leek")
	h.keys("g/pea<enter>")
	sel("Pear")
}
