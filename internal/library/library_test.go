package library

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func tempDir(t *testing.T) string {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestOpenSharesAndReleases(t *testing.T) {
	dir := tempDir(t)
	path := filepath.Join(dir, "a.md")
	l := New()
	d1, rel1, err := l.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d1.InsertMarkdown(RootID, -1, "# One"); err != nil {
		t.Fatal(err)
	}
	// Another path to the same file, via a symlinked directory.
	link := filepath.Join(dir, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	d2, rel2, err := l.Open(filepath.Join(link, "a.md"))
	if err != nil {
		t.Fatal(err)
	}
	if d1 != d2 {
		t.Fatal("the same file opened as two documents")
	}
	rel1()
	rel1() // releasing twice is harmless
	if len(l.Paths()) != 1 {
		t.Fatalf("dropped while still in use: %v", l.Paths())
	}
	rel2()
	if len(l.Paths()) != 0 {
		t.Fatalf("not dropped: %v", l.Paths())
	}

	// Reopening reads the saved file, with new IDs.
	d3, rel3, err := l.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer rel3()
	if d3 == d1 || idOf(t, d3, "One") == "" {
		t.Fatal("not reloaded")
	}
}

func TestOpenRejects(t *testing.T) {
	dir := tempDir(t)
	l := New()
	for _, p := range []string{"rel.md", filepath.Join(dir, "missing", "a.md"), dir} {
		if _, _, err := l.Open(p); !errors.Is(err, ErrInvalid) {
			t.Errorf("Open(%q) = %v, want ErrInvalid", p, err)
		}
	}
}

func TestFileSavedWithoutIDs(t *testing.T) {
	path := filepath.Join(tempDir(t), "a.md")
	if err := os.WriteFile(path, []byte("# A {#same}\n# B {#same +2}\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	d, err := openDocument(path)
	if err != nil {
		t.Fatal(err)
	}
	if id := idOf(t, d, "A"); id == "same" || id == idOf(t, d, "B") {
		t.Errorf("IDs from the file were used: %q", id)
	}
	if err := d.Update(idOf(t, d, "B"), nil, ptr("b body")); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if want := "# A\n\n# B\n\nb body\n"; string(data) != want {
		t.Errorf("file = %q, want %q", data, want)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v, want 0640", info.Mode().Perm())
	}
}

// writeExternally changes the file as another program would, making sure
// its modification time differs from the last write.
func writeExternally(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
}

func TestExternalChange(t *testing.T) {
	path := filepath.Join(tempDir(t), "a.md")
	d, err := openDocument(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.InsertMarkdown(RootID, -1, "# A\n## A1\n# B"); err != nil {
		t.Fatal(err)
	}
	a, a1, b := idOf(t, d, "A"), idOf(t, d, "A1"), idOf(t, d, "B")
	ch, unsub := d.Subscribe()
	defer unsub()

	writeExternally(t, path, "# New\n# A\n## A1\n## A2\n# B\n")

	// An edit made without knowing about the change is refused...
	if err := d.Update(b, ptr("B!"), nil); !errors.Is(err, ErrChanged) {
		t.Fatalf("Update = %v, want ErrChanged", err)
	}
	select {
	case <-ch:
	default:
		t.Error("subscribers not told of the reload")
	}
	// ...and the reloaded tree keeps the IDs of nodes that still match.
	if idOf(t, d, "A") != a || idOf(t, d, "A1") != a1 || idOf(t, d, "B") != b {
		t.Error("matching nodes lost their IDs")
	}
	if idOf(t, d, "A2") == "" || idOf(t, d, "New") == "" {
		t.Error("new nodes missing")
	}
	// Retrying now works and is saved.
	if err := d.Update(b, ptr("B!"), nil); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "# B!") || !strings.HasPrefix(string(data), "# New") {
		t.Errorf("file = %q", data)
	}

	// Reads pick up changes silently.
	writeExternally(t, path, "# Only\n")
	md, _, err := d.Markdown(RootID, -1)
	if err != nil || !strings.HasPrefix(md, "# Only {#") {
		t.Errorf("Markdown = %q, %v", md, err)
	}
}

func TestPollNotices(t *testing.T) {
	path := filepath.Join(tempDir(t), "a.md")
	l := New()
	d, release, err := l.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ch, unsub := d.Subscribe()
	defer unsub()
	writeExternally(t, path, "# From an editor\n")
	select {
	case <-ch:
	case <-time.After(5 * pollInterval):
		t.Fatal("change on disk not noticed")
	}
	if idOf(t, d, "From an editor") == "" {
		t.Error("not reloaded")
	}
}
