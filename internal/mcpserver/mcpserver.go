// Package mcpserver exposes a treecle server to AI agents over MCP.
package mcpserver

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc/status"

	"github.com/tibbes/treecle/internal/library"
	"github.com/tibbes/treecle/internal/pb"
	"github.com/tibbes/treecle/internal/rpc"
)

// Instructions describes the outline format to agents.
const Instructions = `Treecle outlines are trees of nodes that people and AI agents edit at the same time. Each outline is a Markdown file; every tool takes its path as "document" (a .md file in the project directory; relative paths are relative to it). A file that doesn't exist yet is an empty outline. You read and write outlines as Markdown:
- Each heading is a node; its level gives its depth relative to the top of what you read or write (more than six levels is fine). The text under a heading, up to the next heading, is that node's body.
- A heading may end in braces holding the node's id and a count of children not shown, e.g. "## Title {#k3f9 +4}". Leave the braces off nodes you create; the server assigns ids. Ids are not saved in the file, so don't quote them to people.

Make headings carry the substance. Each should be a short line that says something on its own (a point, a question, a hypothesis, a step), not a topic label. Read in order, a subtree's headings alone should make sense; bodies and deeper headings add support and detail.

To add content, use insert_markdown (e.g. to answer a question node, insert the answer under it). Use replace_subtree only to restructure existing nodes; others may be editing at the same time, so read just before replacing and keep changes small.`

// New returns an MCP server backed by the treecle client c, giving access
// to the .md files in dir and its subdirectories.
func New(c pb.TreecleClient, version, dir string) (*mcp.Server, error) {
	dir, err := filepath.Abs(dir)
	if err == nil {
		dir, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		return nil, err
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "treecle", Version: version},
		&mcp.ServerOptions{Instructions: Instructions})
	t := &tools{c: c, dir: dir, held: map[string]bool{}}
	mcp.AddTool(s, &mcp.Tool{
		Name: "read_outline",
		Description: "Read a node and its descendants as Markdown. Omit node_id for the whole outline. " +
			"The result starts with the node's ancestor path. Use depth to limit large subtrees; collapsed nodes show a +N count.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, t.read)
	mcp.AddTool(s, &mcp.Tool{
		Name: "insert_markdown",
		Description: "Add new nodes under a parent. Each heading in the markdown becomes a node (top-level headings become children of the parent, " +
			"deeper headings their descendants). Text before the first heading is appended to the parent's body. Headings must not have ids.",
	}, t.insert)
	mcp.AddTool(s, &mcp.Tool{
		Name: "replace_subtree",
		Description: "Replace a node's subtree. The markdown must have exactly one top-level heading: the node itself. " +
			"Headings with an id ({#id}) refer to existing descendants, which may be edited or rearranged; headings without an id are created; " +
			"a heading with {#id +N} keeps its existing (unshown) children; existing descendants not mentioned are DELETED. " +
			"Typically: read_outline the node, edit the markdown, pass it back.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true)},
	}, t.replace)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "update_node",
		Description: "Change a node's title and/or body (Markdown; headings in it are escaped, not turned into nodes).",
	}, t.update)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "move_node",
		Description: "Move a node (with its descendants) to a new parent. Use an empty new_parent_id for the top level.",
	}, t.move)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "delete_node",
		Description: "Delete a node and all its descendants.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true)},
	}, t.delete)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "search",
		Description: "Find nodes whose title or body contains the query (case-insensitive). Returns ids, titles and paths.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, t.search)
	return s, nil
}

func ptr[T any](v T) *T { return &v }

type tools struct {
	c   pb.TreecleClient
	dir string // canonical

	mu   sync.Mutex
	held map[string]bool
}

// doc checks that path names a .md file within t.dir and returns its
// canonical absolute path. It keeps the document open on the server until
// this process exits, so node ids stay valid between calls.
func (t *tools) doc(ctx context.Context, path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("document is required: the path of the outline's .md file")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(t.dir, path)
	}
	if strings.ToLower(filepath.Ext(path)) != ".md" {
		return "", fmt.Errorf("document must be a .md file: %s", path)
	}
	canon, err := library.Canonical(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(t.dir, canon); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("document must be inside %s: %s", t.dir, canon)
	}
	return canon, t.hold(canon)
}

func (t *tools) hold(doc string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.held[doc] {
		return nil
	}
	stream, err := t.c.Watch(context.Background(), &pb.WatchRequest{Document: doc})
	if err == nil {
		_, err = stream.Recv() // the document is open once the first event arrives
	}
	if err != nil {
		return rpcErr(err)
	}
	t.held[doc] = true
	go func() {
		for {
			if _, err := stream.Recv(); err != nil {
				t.mu.Lock()
				delete(t.held, doc) // e.g. the server restarted
				t.mu.Unlock()
				return
			}
		}
	}()
	return nil
}

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

// rpcErr makes gRPC errors readable for the model.
func rpcErr(err error) error {
	if st, ok := status.FromError(err); ok {
		return fmt.Errorf("%s", st.Message())
	}
	return err
}

func formatPath(path []*pb.PathEntry) string { return rpc.FormatPath(rpc.PathFromPB(path)) }

type readIn struct {
	Document string `json:"document" jsonschema:"path of the outline's .md file"`
	NodeID string `json:"node_id,omitempty" jsonschema:"id of the node to read; omit for the whole outline"`
	Depth  *int32 `json:"depth,omitempty" jsonschema:"levels of descendants to include; omit for all"`
}

func (t *tools) read(ctx context.Context, _ *mcp.CallToolRequest, in readIn) (*mcp.CallToolResult, any, error) {
	doc, err := t.doc(ctx, in.Document)
	if err != nil {
		return nil, nil, err
	}
	r, err := t.c.GetMarkdown(ctx, &pb.GetRequest{Document: doc, Id: in.NodeID, Depth: in.Depth})
	if err != nil {
		return nil, nil, rpcErr(err)
	}
	md := r.Markdown
	if md == "" {
		md = "(empty)\n"
	}
	if in.NodeID == "" {
		return text(md), nil, nil
	}
	return text("Path: " + formatPath(r.Path) + "\n\n" + md), nil, nil
}

type insertIn struct {
	Document string `json:"document" jsonschema:"path of the outline's .md file"`
	ParentID string `json:"parent_id" jsonschema:"id of the parent node; empty string for the top level"`
	Markdown string `json:"markdown" jsonschema:"markdown whose headings become the new nodes"`
	Index    *int32 `json:"index,omitempty" jsonschema:"position among the parent's children (0 = first); omit to append"`
}

func (t *tools) insert(ctx context.Context, _ *mcp.CallToolRequest, in insertIn) (*mcp.CallToolResult, any, error) {
	doc, err := t.doc(ctx, in.Document)
	if err != nil {
		return nil, nil, err
	}
	r, err := t.c.Insert(ctx, &pb.InsertRequest{Document: doc, ParentId: in.ParentID, Index: in.Index,
		Content: &pb.InsertRequest_Markdown{Markdown: in.Markdown}})
	if err != nil {
		return nil, nil, rpcErr(err)
	}
	return text(fmt.Sprintf("Inserted %d top-level node(s): %s", len(r.Ids), strings.Join(r.Ids, ", "))), nil, nil
}

type replaceIn struct {
	Document string `json:"document" jsonschema:"path of the outline's .md file"`
	NodeID   string `json:"node_id" jsonschema:"id of the node whose subtree is replaced"`
	Markdown string `json:"markdown" jsonschema:"the new subtree, with the node itself as the single top-level heading"`
}

func (t *tools) replace(ctx context.Context, _ *mcp.CallToolRequest, in replaceIn) (*mcp.CallToolResult, any, error) {
	doc, err := t.doc(ctx, in.Document)
	if err != nil {
		return nil, nil, err
	}
	if in.NodeID == "" {
		return nil, nil, fmt.Errorf("node_id is required")
	}
	r, err := t.c.Replace(ctx, &pb.ReplaceRequest{Document: doc, Id: in.NodeID, Markdown: in.Markdown})
	if err != nil {
		return nil, nil, rpcErr(err)
	}
	return text(fmt.Sprintf("Created %d, updated %d, deleted %d node(s).", r.Created, r.Updated, r.Deleted)), nil, nil
}

type updateIn struct {
	Document string `json:"document" jsonschema:"path of the outline's .md file"`
	NodeID string  `json:"node_id"`
	Title  *string `json:"title,omitempty" jsonschema:"new title; omit to leave unchanged"`
	Body   *string `json:"body,omitempty" jsonschema:"new body (Markdown); omit to leave unchanged"`
}

func (t *tools) update(ctx context.Context, _ *mcp.CallToolRequest, in updateIn) (*mcp.CallToolResult, any, error) {
	doc, err := t.doc(ctx, in.Document)
	if err != nil {
		return nil, nil, err
	}
	if _, err := t.c.Update(ctx, &pb.UpdateRequest{Document: doc, Id: in.NodeID, Title: in.Title, Body: in.Body}); err != nil {
		return nil, nil, rpcErr(err)
	}
	return text("Updated."), nil, nil
}

type moveIn struct {
	Document string `json:"document" jsonschema:"path of the outline's .md file"`
	NodeID      string `json:"node_id"`
	NewParentID string `json:"new_parent_id" jsonschema:"id of the new parent; empty string for the top level"`
	Index       *int32 `json:"index,omitempty" jsonschema:"position among the new parent's children; omit to append"`
}

func (t *tools) move(ctx context.Context, _ *mcp.CallToolRequest, in moveIn) (*mcp.CallToolResult, any, error) {
	doc, err := t.doc(ctx, in.Document)
	if err != nil {
		return nil, nil, err
	}
	if _, err := t.c.Move(ctx, &pb.MoveRequest{Document: doc, Id: in.NodeID, NewParentId: in.NewParentID, Index: in.Index}); err != nil {
		return nil, nil, rpcErr(err)
	}
	return text("Moved."), nil, nil
}

type deleteIn struct {
	Document string `json:"document" jsonschema:"path of the outline's .md file"`
	NodeID string `json:"node_id"`
}

func (t *tools) delete(ctx context.Context, _ *mcp.CallToolRequest, in deleteIn) (*mcp.CallToolResult, any, error) {
	doc, err := t.doc(ctx, in.Document)
	if err != nil {
		return nil, nil, err
	}
	if _, err := t.c.Delete(ctx, &pb.DeleteRequest{Document: doc, Id: in.NodeID}); err != nil {
		return nil, nil, rpcErr(err)
	}
	return text("Deleted."), nil, nil
}

type searchIn struct {
	Document string `json:"document" jsonschema:"path of the outline's .md file"`
	Query string `json:"query"`
	Limit int32  `json:"limit,omitempty" jsonschema:"maximum number of results (default 50)"`
}

func (t *tools) search(ctx context.Context, _ *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, any, error) {
	doc, err := t.doc(ctx, in.Document)
	if err != nil {
		return nil, nil, err
	}
	if in.Limit == 0 {
		in.Limit = 50
	}
	r, err := t.c.Search(ctx, &pb.SearchRequest{Document: doc, Query: in.Query, Limit: in.Limit})
	if err != nil {
		return nil, nil, rpcErr(err)
	}
	if len(r.Results) == 0 {
		return text("No matches."), nil, nil
	}
	var b strings.Builder
	for _, res := range r.Results {
		fmt.Fprintf(&b, "- %s {#%s} — in %s\n", res.Title, res.Id, formatPath(res.Path))
	}
	return text(b.String()), nil, nil
}
