package library

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tibbes/treecle/internal/outline"
)

// RootID is the ID used to refer to the untitled document root.
const RootID = ""

var (
	ErrNotFound = errors.New("node not found")
	ErrInvalid  = errors.New("invalid request")
	// ErrChanged is returned by an edit when the file was changed outside
	// treecle since it was last read. The document has been reloaded, so
	// the edit can be retried after reading it again.
	ErrChanged = errors.New("the file was changed outside treecle and has been reloaded; read it again and retry")
)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Document is one outline file: its tree, which every change is saved
// back to, and the clients subscribed to changes. It is safe for concurrent
// use.
//
// IDs are not persisted: nodes get new ones when the file is loaded, and
// the file is written without them, so it stays ordinary Markdown.
type Document struct {
	mu      sync.Mutex
	root    *outline.Node
	byID    map[string]*outline.Node
	parent  map[*outline.Node]*outline.Node
	version uint64
	path    string // "" means in-memory only
	disk    os.FileInfo
	subs    map[chan uint64]struct{}
}

// newDocument returns an empty in-memory document.
func newDocument() *Document {
	d := &Document{root: &outline.Node{}, subs: map[chan uint64]struct{}{}}
	d.reindex()
	return d
}

// openDocument loads the document from a Markdown file. A missing file is
// an empty document; the file is created by the first change.
func openDocument(path string) (*Document, error) {
	d := newDocument()
	d.path = path
	if err := d.load(); err != nil {
		return nil, err
	}
	return d, nil
}

// load (re)reads the file. Nodes that match the current tree (see keepIDs)
// keep their IDs; the rest get new ones. Called with d.mu held, or before d
// is shared.
func (d *Document) load() error {
	info, err := os.Stat(d.path)
	var data []byte
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case !info.Mode().IsRegular():
		return fmt.Errorf("%s is not a regular file", d.path)
	default:
		if data, err = os.ReadFile(d.path); err != nil {
			return err
		}
	}
	root := outline.Parse(string(data))
	root.Walk(func(n *outline.Node) bool {
		n.ID, n.Hidden = "", 0
		return true
	})
	keepIDs(d.root, root)
	d.root = root
	d.reindex()
	d.root.Walk(func(n *outline.Node) bool {
		if n != d.root && n.ID == "" {
			n.ID = d.newID()
			d.byID[n.ID] = n
		}
		return true
	})
	d.reindex()
	d.disk = info
	return nil
}

// keepIDs copies IDs from old to the nodes of cur that correspond to them:
// children of corresponding parents with the same title, matched in order.
func keepIDs(old, cur *outline.Node) {
	used := make([]bool, len(old.Children))
	next := 0
	for _, c := range cur.Children {
		for i := next; i < len(old.Children); i++ {
			if !used[i] && old.Children[i].Title == c.Title {
				used[i], next = true, i+1
				c.ID = old.Children[i].ID
				keepIDs(old.Children[i], c)
				break
			}
		}
	}
}

// sync reloads the file if it has changed since it was last read or
// written, and reports whether it did. Called with d.mu held.
func (d *Document) sync() (bool, error) {
	if d.path == "" {
		return false, nil
	}
	info, err := os.Stat(d.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if sameFile(d.disk, info) {
		return false, nil
	}
	if err := d.load(); err != nil {
		return false, err
	}
	d.notify()
	return true, nil
}

func sameFile(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// Sync reloads the file if it has changed outside treecle, notifying
// subscribers.
func (d *Document) Sync() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, err := d.sync()
	return err
}

// beginEdit is called with d.mu held before changing the tree. It fails
// with ErrChanged if the file had changed outside treecle.
func (d *Document) beginEdit() error {
	changed, err := d.sync()
	if err != nil {
		return err
	}
	if changed {
		return ErrChanged
	}
	return nil
}

// beginRead is called with d.mu held before reading the tree.
func (d *Document) beginRead() error {
	_, err := d.sync()
	return err
}

func (d *Document) reindex() {
	d.byID = map[string]*outline.Node{}
	d.parent = map[*outline.Node]*outline.Node{}
	d.root.Walk(func(n *outline.Node) bool {
		if n != d.root {
			d.byID[n.ID] = n
		}
		for _, c := range n.Children {
			d.parent[c] = n
		}
		return true
	})
}

const idAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

func (d *Document) newID() string {
	for length := 4; ; length++ {
		for range 20 {
			b := make([]byte, length)
			for i := range b {
				b[i] = idAlphabet[rand.IntN(len(idAlphabet))]
			}
			if id := string(b); d.byID[id] == nil {
				return id
			}
		}
	}
}

func (d *Document) lookup(id string) (*outline.Node, error) {
	if id == RootID {
		return d.root, nil
	}
	if n := d.byID[id]; n != nil {
		return n, nil
	}
	return nil, fmt.Errorf("%w: %q", ErrNotFound, id)
}

// notify is called with d.mu held after the tree changes.
func (d *Document) notify() {
	d.version++
	for ch := range d.subs {
		select {
		case <-ch:
		default:
		}
		ch <- d.version
	}
}

// commit is called with d.mu held after every successful change.
func (d *Document) commit() error {
	d.notify()
	if d.path == "" {
		return nil
	}
	doc := d.root.Clone()
	doc.Walk(func(n *outline.Node) bool { n.ID = ""; return true })
	if err := writeFileAtomic(d.path, []byte(outline.Format(doc))); err != nil {
		return err
	}
	info, err := os.Stat(d.path)
	if err != nil {
		return err
	}
	d.disk = info
	return nil
}

func writeFileAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".treecle-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// Keep the existing file's permissions rather than CreateTemp's 0600.
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	if err := os.Chmod(f.Name(), mode); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// Path returns the document's file.
func (d *Document) Path() string { return d.path }

// Subscribe returns a channel which receives the latest version number
// after changes. Intermediate versions may be skipped. Call the returned
// function to unsubscribe.
func (d *Document) Subscribe() (<-chan uint64, func()) {
	ch := make(chan uint64, 1)
	d.mu.Lock()
	d.subs[ch] = struct{}{}
	d.mu.Unlock()
	return ch, func() {
		d.mu.Lock()
		delete(d.subs, ch)
		d.mu.Unlock()
	}
}

// Version returns the current version number.
func (d *Document) Version() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.version
}

// PathEntry is an ancestor of a node.
type PathEntry struct{ ID, Title string }

// Get returns a copy of the subtree at id, limited to depth levels below
// it (depth < 0 means unlimited). Nodes at the depth limit have their
// Hidden count set. It also returns the node's ancestors (excluding the
// root), outermost first.
func (d *Document) Get(id string, depth int) (*outline.Node, []PathEntry, uint64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.beginRead(); err != nil {
		return nil, nil, 0, err
	}
	n, err := d.lookup(id)
	if err != nil {
		return nil, nil, 0, err
	}
	var path []PathEntry
	for p := d.parent[n]; p != nil && p != d.root; p = d.parent[p] {
		path = append([]PathEntry{{p.ID, p.Title}}, path...)
	}
	return copyDepth(n, depth), path, d.version, nil
}

func copyDepth(n *outline.Node, depth int) *outline.Node {
	c := &outline.Node{ID: n.ID, Title: n.Title, Body: n.Body}
	if depth == 0 {
		c.Hidden = len(n.Children)
		return c
	}
	for _, ch := range n.Children {
		c.Children = append(c.Children, copyDepth(ch, depth-1))
	}
	return c
}

// Markdown returns the Markdown view of the subtree at id (or the whole
// document if id is RootID). For the root, depth counts from the top-level
// headings: depth 0 shows just the top-level headings, with +N counts.
func (d *Document) Markdown(id string, depth int) (string, []PathEntry, error) {
	if id == RootID && depth >= 0 {
		depth++
	}
	n, path, _, err := d.Get(id, depth)
	if err != nil {
		return "", nil, err
	}
	if id == RootID {
		return outline.Format(n), path, nil
	}
	return outline.FormatSubtree(n), path, nil
}

// SearchResult is a node matching a search.
type SearchResult struct {
	ID, Title string
	Path      []PathEntry
}

// Search returns nodes whose title or body contains query
// (case-insensitively), in document order.
func (d *Document) Search(query string, limit int) ([]SearchResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.beginRead(); err != nil {
		return nil, err
	}
	q := strings.ToLower(query)
	var res []SearchResult
	var rec func(n *outline.Node, path []PathEntry)
	rec = func(n *outline.Node, path []PathEntry) {
		if limit > 0 && len(res) >= limit {
			return
		}
		if n != d.root && (strings.Contains(strings.ToLower(n.Title), q) || strings.Contains(strings.ToLower(n.Body), q)) {
			res = append(res, SearchResult{n.ID, n.Title, append([]PathEntry(nil), path...)})
		}
		if n != d.root {
			path = append(path, PathEntry{n.ID, n.Title})
		}
		for _, c := range n.Children {
			rec(c, path)
		}
	}
	rec(d.root, nil)
	return res, nil
}

func clampIndex(index, n int) int {
	if index < 0 || index > n {
		return n
	}
	return index
}

func insertAt(list []*outline.Node, index int, nodes ...*outline.Node) []*outline.Node {
	index = clampIndex(index, len(list))
	return append(list[:index], append(append([]*outline.Node(nil), nodes...), list[index:]...)...)
}

// prepareNew validates and normalises new nodes, which must not have IDs,
// and assigns them IDs. It does not modify the tree.
func (d *Document) prepareNew(nodes []*outline.Node) ([]string, error) {
	var top []string
	for _, n := range nodes {
		var err error
		n.Walk(func(x *outline.Node) bool {
			if x.ID != "" {
				err = invalid("new node %q must not have an id (#%s)", x.Title, x.ID)
			}
			if x.Hidden > 0 {
				err = invalid("new node %q must not have hidden children", x.Title)
			}
			return err == nil
		})
		if err != nil {
			return nil, err
		}
	}
	assigned := map[string]bool{}
	for _, n := range nodes {
		n.Walk(func(x *outline.Node) bool {
			x.Title = outline.NormalizeTitle(x.Title)
			x.Body = outline.NormalizeBody(x.Body)
			for x.ID == "" || assigned[x.ID] {
				x.ID = d.newID()
			}
			assigned[x.ID] = true
			return true
		})
		top = append(top, n.ID)
	}
	return top, nil
}

// Insert adds new nodes (with their descendants) as children of parentID
// at index (index < 0 appends). The nodes must not have IDs. It returns
// the IDs assigned to the top-level inserted nodes.
func (d *Document) Insert(parentID string, index int, nodes []*outline.Node) ([]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.beginEdit(); err != nil {
		return nil, err
	}
	p, err := d.lookup(parentID)
	if err != nil {
		return nil, err
	}
	nodes = cloneAll(nodes)
	ids, err := d.prepareNew(nodes)
	if err != nil {
		return nil, err
	}
	p.Children = insertAt(p.Children, index, nodes...)
	d.reindex()
	return ids, d.commit()
}

func cloneAll(nodes []*outline.Node) []*outline.Node {
	out := make([]*outline.Node, len(nodes))
	for i, n := range nodes {
		out[i] = n.Clone()
	}
	return out
}

// InsertMarkdown parses md and inserts its headings as children of
// parentID at index. Any text before the first heading is appended to the
// parent's body.
func (d *Document) InsertMarkdown(parentID string, index int, md string) ([]string, error) {
	doc := outline.Parse(md)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.beginEdit(); err != nil {
		return nil, err
	}
	p, err := d.lookup(parentID)
	if err != nil {
		return nil, err
	}
	ids, err := d.prepareNew(doc.Children)
	if err != nil {
		return nil, err
	}
	if doc.Body != "" {
		p.Body = outline.NormalizeBody(strings.TrimSpace(p.Body + "\n\n" + doc.Body))
	} else if len(doc.Children) == 0 {
		return nil, nil
	}
	p.Children = insertAt(p.Children, index, doc.Children...)
	d.reindex()
	return ids, d.commit()
}

// Update changes a node's title and/or body (nil means unchanged). The
// values are normalised.
func (d *Document) Update(id string, title, body *string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.beginEdit(); err != nil {
		return err
	}
	n, err := d.lookup(id)
	if err != nil {
		return err
	}
	if n == d.root && title != nil && *title != "" {
		return invalid("the root has no title")
	}
	if title != nil {
		n.Title = outline.NormalizeTitle(*title)
	}
	if body != nil {
		n.Body = outline.NormalizeBody(*body)
	}
	return d.commit()
}

// Delete removes a node and all its descendants.
func (d *Document) Delete(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.beginEdit(); err != nil {
		return err
	}
	n, err := d.lookup(id)
	if err != nil {
		return err
	}
	if n == d.root {
		return invalid("cannot delete the root")
	}
	d.detach(n)
	d.reindex()
	return d.commit()
}

func (d *Document) detach(n *outline.Node) (parent *outline.Node, index int) {
	p := d.parent[n]
	for i, c := range p.Children {
		if c == n {
			p.Children = append(p.Children[:i], p.Children[i+1:]...)
			return p, i
		}
	}
	panic("library: node not found in parent")
}

// Move makes id a child of newParentID at index (index < 0 appends). The
// index is interpreted after the node has been removed from its old
// position.
func (d *Document) Move(id, newParentID string, index int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.beginEdit(); err != nil {
		return err
	}
	n, err := d.lookup(id)
	if err != nil {
		return err
	}
	p, err := d.lookup(newParentID)
	if err != nil {
		return err
	}
	if n == d.root {
		return invalid("cannot move the root")
	}
	for a := p; a != nil; a = d.parent[a] {
		if a == n {
			return invalid("cannot move a node into itself or its descendants")
		}
	}
	d.detach(n)
	p.Children = insertAt(p.Children, index, n)
	d.reindex()
	return d.commit()
}

// ReplaceResult summarises the effect of Replace.
type ReplaceResult struct {
	Created, Updated, Deleted int
}

// Replace replaces the subtree at id with the tree described by md. md
// must contain exactly one top-level heading, which represents the node
// itself; its ID must be absent or equal to id.
//
// Within the subtree:
//   - headings with an ID refer to existing descendants of id (they may be
//     moved, retitled or have their bodies changed);
//   - headings without an ID create new nodes;
//   - a heading with a hidden-children count ("+N") keeps that node's
//     existing children, and must not have children of its own in md;
//   - existing descendants that are not mentioned (and are not kept by a
//     "+N" ancestor) are deleted.
//
// If id is RootID, md describes the whole document: the preamble is the
// root's body and every top-level heading is a child of the root.
func (d *Document) Replace(id string, md string) (ReplaceResult, error) {
	doc := outline.Parse(md)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.beginEdit(); err != nil {
		return ReplaceResult{}, err
	}
	target, err := d.lookup(id)
	if err != nil {
		return ReplaceResult{}, err
	}
	newTop := doc
	if target != d.root {
		if len(doc.Children) != 1 || doc.Body != "" {
			return ReplaceResult{}, invalid("markdown must consist of exactly one top-level heading (the node #%s) and its descendants", id)
		}
		newTop = doc.Children[0]
		if newTop.ID != "" && newTop.ID != id {
			return ReplaceResult{}, invalid("top-level heading has id #%s, expected #%s", newTop.ID, id)
		}
		if newTop.Hidden > 0 && len(newTop.Children) > 0 {
			return ReplaceResult{}, invalid("top-level heading has both a hidden-children count and children")
		}
		newTop.ID = id
	}

	// Existing descendants of target.
	old := map[string]*outline.Node{}
	target.Walk(func(n *outline.Node) bool {
		if n != target {
			old[n.ID] = n
		}
		return true
	})

	// Validate references and collect kept nodes.
	mentioned := map[string]bool{}
	kept := map[string]bool{} // descendants kept via +N
	if newTop.Hidden > 0 {
		for id := range old {
			kept[id] = true
		}
	}
	var verr error
	doc.Walk(func(n *outline.Node) bool {
		if n == doc || n == newTop {
			return true
		}
		switch {
		case n.ID != "" && old[n.ID] == nil:
			if d.byID[n.ID] != nil {
				verr = invalid("#%s is not inside #%s; use move to bring in nodes from elsewhere", n.ID, id)
			} else {
				verr = invalid("unknown id #%s (omit the id to create a new node)", n.ID)
			}
		case n.ID != "" && mentioned[n.ID]:
			verr = invalid("#%s appears more than once", n.ID)
		case n.Hidden > 0 && len(n.Children) > 0:
			verr = invalid("heading %q has both a hidden-children count and children", n.Title)
		case n.Hidden > 0 && n.ID == "":
			verr = invalid("new heading %q must not have a hidden-children count", n.Title)
		}
		if verr != nil {
			return false
		}
		if n.ID != "" {
			mentioned[n.ID] = true
		}
		if n.Hidden > 0 {
			for _, c := range old[n.ID].Children {
				c.Walk(func(x *outline.Node) bool {
					kept[x.ID] = true
					return true
				})
			}
		}
		return true
	})
	if verr != nil {
		return ReplaceResult{}, verr
	}
	for id := range mentioned {
		if kept[id] {
			return ReplaceResult{}, invalid("#%s appears both explicitly and inside a hidden (+N) subtree", id)
		}
	}

	// Apply.
	var res ReplaceResult
	var build func(n *outline.Node) *outline.Node
	build = func(n *outline.Node) *outline.Node {
		var dst *outline.Node
		switch {
		case n.ID == "":
			dst = &outline.Node{ID: d.newID()}
			d.byID[dst.ID] = dst // reserve
			res.Created++
		case n == newTop:
			dst = target
		default:
			dst = old[n.ID]
		}
		title, body := outline.NormalizeTitle(n.Title), outline.NormalizeBody(n.Body)
		if n.ID != "" && (dst.Title != title || dst.Body != body) {
			res.Updated++
		}
		if dst != d.root {
			dst.Title = title
		}
		dst.Body = body
		if n.Hidden == 0 {
			kids := make([]*outline.Node, len(n.Children))
			for i, c := range n.Children {
				kids[i] = build(c)
			}
			dst.Children = kids
		}
		return dst
	}
	build(newTop)
	for id := range old {
		if !mentioned[id] && !kept[id] {
			res.Deleted++
		}
	}
	d.reindex()
	return res, d.commit()
}
