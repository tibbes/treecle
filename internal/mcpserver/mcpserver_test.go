package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tibbes/treecle/internal/actions"
	"github.com/tibbes/treecle/internal/rpc"
	"github.com/tibbes/treecle/internal/library"
)

func TestTools(t *testing.T) {
	dir, err := os.MkdirTemp("", "tc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	dir, _ = filepath.EvalSymlinks(dir)
	sock := filepath.Join(dir, "s.sock")
	l, err := rpc.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	lib := library.New()
	g := rpc.NewServer(lib, actions.NewRunner(dir, nil, nil))
	go g.Serve(l)
	defer g.Stop()
	c, closeFn, err := rpc.Dial(sock, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, ct := mcp.NewInMemoryTransports()
	srv, err := New(c, "test", dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	call := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		if _, ok := args["document"]; !ok {
			args["document"] = "notes.md"
		}
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var b strings.Builder
		for _, c := range r.Content {
			b.WriteString(c.(*mcp.TextContent).Text)
		}
		return b.String(), r.IsError
	}

	out, isErr := call("insert_markdown", map[string]any{"parent_id": "", "markdown": "# Why is the sky blue?"})
	if isErr {
		t.Fatal(out)
	}
	q := regexp.MustCompile(`[a-z0-9]{4,}$`).FindString(out)
	out, _ = call("insert_markdown", map[string]any{"parent_id": q, "markdown": "Rayleigh scattering.\n# Short wavelengths scatter more\n## Details\n"})
	out, _ = call("read_outline", map[string]any{"node_id": q, "depth": 1})
	if !strings.Contains(out, "Path: (top level)") || !strings.Contains(out, "Rayleigh scattering.") ||
		!regexp.MustCompile(`## Short wavelengths scatter more \{#[a-z0-9]+ \+1\}`).MatchString(out) {
		t.Errorf("read_outline:\n%s", out)
	}
	md := strings.SplitN(out, "\n\n", 2)[1] // strip Path line
	md = strings.Replace(md, "# Why is the sky blue?", "# Why is the sky blue? (answered)", 1)
	out, isErr = call("replace_subtree", map[string]any{"node_id": q, "markdown": md})
	if isErr || out != "Created 0, updated 1, deleted 0 node(s)." {
		t.Errorf("replace_subtree: %s", out)
	}
	out, _ = call("search", map[string]any{"query": "details"})
	if !strings.Contains(out, "Details {#") || !strings.Contains(out, "Why is the sky blue? (answered)") {
		t.Errorf("search:\n%s", out)
	}
	out, isErr = call("delete_node", map[string]any{"node_id": "nope"})
	if !isErr || !strings.Contains(out, "not found") {
		t.Errorf("delete_node unknown: %v %s", isErr, out)
	}

	// Ids stay valid between calls: the document is held open.
	if paths := lib.Paths(); len(paths) != 1 || paths[0] != filepath.Join(dir, "notes.md") {
		t.Errorf("open documents = %v", paths)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "notes.md")); err != nil || !strings.HasPrefix(string(data), "# Why is the sky blue? (answered)\n") {
		t.Errorf("notes.md = %q, %v", data, err)
	}

	// Only .md files inside the directory.
	outside, err := os.MkdirTemp("", "tc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(outside)
	if err := os.Symlink(outside, filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}
	for _, doc := range []string{"", "notes.txt", "../x.md", filepath.Join(outside, "x.md"), "escape/x.md"} {
		if out, isErr := call("read_outline", map[string]any{"document": doc}); !isErr {
			t.Errorf("document %q allowed: %s", doc, out)
		}
	}
	if out, isErr := call("read_outline", map[string]any{"document": "sub/../other.md"}); isErr || out != "(empty)\n" {
		t.Errorf("new document: %v %s", isErr, out)
	}
}
