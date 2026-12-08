// Package tui is the terminal outliner client.
package tui

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/tibbes/treecle/internal/outline"
	"github.com/tibbes/treecle/internal/pb"
	"github.com/tibbes/treecle/internal/rpc"
)

// Run starts the TUI on document (an absolute path), connected to client c.
func Run(c pb.TreecleClient, document string) error {
	m := newModel(c, document)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.watch(ctx)
	_, err := tea.NewProgram(m).Run()
	return err
}

type mode int

const (
	modeNormal mode = iota
	modeEditTitle
	modeEditBody
	modeConfirmDelete
	modePickAction
	modeSearch
)

type row struct {
	node  *outline.Node
	depth int
}

type model struct {
	c       pb.TreecleClient
	doc     string // absolute path of the document
	changes chan watchEvent

	root      *outline.Node
	parent    map[*outline.Node]*outline.Node
	byID      map[string]*outline.Node
	collapsed map[string]bool
	rows      []row
	sel       int
	selID     string
	offset    int

	width, height int
	mode          mode
	title         textinput.Model
	body          textarea.Model
	editID        string
	editIsNew     bool
	// editPending is set while editing a just-inserted node that has not
	// yet appeared in a fetched tree.
	editPending bool
	version     uint64
	// runs holds the latest action run for each node.
	runs    map[string]*pb.Run
	actions []string // offered by the action picker
	// Search (see search.go): the query being typed, its terms, the nodes
	// matching and their ancestors, the selection before the search, and
	// the last accepted query, for n and N.
	search       textinput.Model
	terms        []string
	matches      map[string]bool
	onPath       map[string]bool
	searchFrom   string
	lastQuery    string
	showHelp     bool
	disconnected bool
	// reconnected is set after connecting to a (possibly restarted) server
	// whose node IDs may all have changed; see remapIDs.
	reconnected bool
	// loaded is set once the first tree has arrived.
	loaded bool
	status string
}

func newModel(c pb.TreecleClient, document string) *model {
	ti := textinput.New()
	ti.Prompt = ""
	si := textinput.New()
	si.Prompt = ""
	ta := textarea.New()
	ta.ShowLineNumbers = false
	ta.Prompt = ""
	return &model{
		c:         c,
		doc:       document,
		changes:   make(chan watchEvent, 4),
		root:      &outline.Node{},
		collapsed: map[string]bool{},
		title:     ti,
		search:    si,
		body:      ta,
		width:     80,
		height:    24,
	}
}

// Messages.
type (
	// changedMsg reports a change notification from the server.
	changedMsg watchEvent
	treeMsg    struct {
		root    *outline.Node
		version uint64
		runs    []*pb.Run
	}
	actionsMsg struct {
		names []string
		dir   string
	}
	errMsg      struct{ err error }
	selectMsg   struct{ id string }
	insertedMsg struct {
		id   string
		edit bool
	}
	editorDoneMsg struct {
		id, file string
		err      error
	}
)

type watchEvent int

const (
	evChanged      watchEvent = iota // the tree changed
	evConnected                      // (re)connected: versions restart
	evDisconnected                   // lost the connection
)

// watch reconnects to the server's change stream for as long as ctx lives,
// signalling on m.changes. Change events are coalesced; connection events
// are always delivered.
func (m *model) watch(ctx context.Context) {
	send := func(ev watchEvent) {
		select {
		case m.changes <- ev:
		case <-ctx.Done():
		}
	}
	connected := true // the TUI starts by fetching, as if connected
	for ctx.Err() == nil {
		stream, err := m.c.Watch(ctx, &pb.WatchRequest{Document: m.doc})
		if err == nil {
			first := true
			for {
				if _, err = stream.Recv(); err != nil {
					break
				}
				switch {
				case first && !connected:
					connected = true
					send(evConnected)
				case !first:
					select {
					case m.changes <- evChanged:
					default:
					}
				}
				first = false
			}
		}
		if connected && ctx.Err() == nil {
			connected = false
			send(evDisconnected)
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (m *model) waitChange() tea.Msg {
	return changedMsg(<-m.changes)
}

func (m *model) fetch() tea.Msg {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := m.c.Get(ctx, &pb.GetRequest{Document: m.doc})
	if err != nil {
		return errMsg{err}
	}
	runs, err := m.c.ListRuns(ctx, &pb.ListRunsRequest{Document: m.doc})
	if err != nil {
		return errMsg{err}
	}
	return treeMsg{rpc.FromPB(r.Node), r.Version, runs.Runs}
}

// call runs an RPC in a Cmd, reporting only errors.
func call(f func(ctx context.Context) error) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := f(ctx); err != nil {
			return errMsg{err}
		}
		return nil
	}
}

func (m *model) Init() tea.Cmd {
	return tea.Batch(m.waitChange, m.fetch)
}

func (m *model) setTree(root *outline.Node) {
	m.root = root
	m.parent = map[*outline.Node]*outline.Node{}
	m.byID = map[string]*outline.Node{}
	root.Walk(func(n *outline.Node) bool {
		m.byID[n.ID] = n
		for _, c := range n.Children {
			m.parent[c] = n
		}
		return true
	})
	m.rebuildRows()
}

// remapIDs carries the selection, folds and edit target over to a tree from
// a restarted server, which assigns new IDs, by matching nodes at the same
// position with the same title.
func (m *model) remapIDs(root *outline.Node) {
	if m.root == nil {
		return
	}
	ids := map[string]string{}
	var rec func(old, cur *outline.Node)
	rec = func(old, cur *outline.Node) {
		for i, o := range old.Children {
			if i < len(cur.Children) && cur.Children[i].Title == o.Title {
				ids[o.ID] = cur.Children[i].ID
				rec(o, cur.Children[i])
			}
		}
	}
	rec(m.root, root)
	collapsed := map[string]bool{}
	for id := range m.collapsed {
		if n, ok := ids[id]; ok {
			collapsed[n] = true
		}
	}
	m.collapsed = collapsed
	if n, ok := ids[m.selID]; ok {
		m.selID = n
	}
	if n, ok := ids[m.editID]; ok {
		m.editID = n
	}
}

func (m *model) rebuildRows() {
	m.rows = m.rows[:0]
	filter := m.filtering()
	if filter {
		m.findMatches()
	}
	var rec func(n *outline.Node, depth int)
	rec = func(n *outline.Node, depth int) {
		for _, c := range n.Children {
			if filter && !m.matches[c.ID] && !m.onPath[c.ID] {
				continue
			}
			m.rows = append(m.rows, row{c, depth})
			if m.expanded(c) {
				rec(c, depth+1)
			}
		}
	}
	rec(m.root, 0)
	found := false
	if i := m.rowOf(m.selID); i >= 0 {
		m.sel, found = i, true
	}
	// While searching, the selection is always on a match.
	if filter && !m.matches[m.selID] {
		if i := m.matchRow(-1, 1); i >= 0 {
			m.sel, found = i, true
			m.selID = m.rows[i].node.ID
		}
	}
	m.sel = max(0, min(m.sel, len(m.rows)-1))
	// While a just-inserted node is pending, keep it as the selection.
	pending := m.editPending && m.selID == m.editID
	switch {
	case found || pending:
	case len(m.rows) > 0:
		m.selID = m.rows[m.sel].node.ID
	default:
		m.selID = ""
	}
	m.scroll()
}

// expanded reports whether n's children are shown: while searching, those
// of ancestors of matches; otherwise those of nodes not folded.
func (m *model) expanded(n *outline.Node) bool {
	if m.filtering() {
		return m.onPath[n.ID]
	}
	return !m.collapsed[n.ID]
}

func (m *model) rowOf(id string) int {
	for i, r := range m.rows {
		if r.node.ID == id {
			return i
		}
	}
	return -1
}

func (m *model) listHeight() int { return max(1, m.height-1) }

func (m *model) scroll() {
	h := m.listHeight()
	if m.sel < m.offset {
		m.offset = m.sel
	}
	if m.sel >= m.offset+h {
		m.offset = m.sel - h + 1
	}
	m.offset = max(0, min(m.offset, len(m.rows)-h))
}

func (m *model) selected() *outline.Node {
	if len(m.rows) == 0 {
		return nil
	}
	return m.rows[m.sel].node
}

func (m *model) selectRow(i int) {
	if len(m.rows) == 0 {
		return
	}
	m.sel = max(0, min(i, len(m.rows)-1))
	m.selID = m.rows[m.sel].node.ID
	m.scroll()
}

// expandTo makes sure every ancestor of id is expanded.
func (m *model) expandTo(id string) {
	for p := m.parent[m.byID[id]]; p != nil; p = m.parent[p] {
		delete(m.collapsed, p.ID)
	}
}

func indexIn(p, n *outline.Node) int {
	for i, c := range p.Children {
		if c == n {
			return i
		}
	}
	return -1
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.scroll()
		return m, nil
	case changedMsg:
		switch watchEvent(msg) {
		case evDisconnected:
			m.disconnected = true
			return m, m.waitChange
		case evConnected:
			// A restarted server numbers versions from zero again.
			m.disconnected = false
			m.reconnected = true
			m.version = 0
			m.status = ""
		}
		return m, tea.Batch(m.waitChange, m.fetch)
	case treeMsg:
		if msg.version < m.version {
			return m, nil // a slower, older fetch
		}
		m.version = msg.version
		m.runs = map[string]*pb.Run{}
		for _, r := range msg.runs { // oldest first, so the latest wins
			m.runs[r.NodeId] = r
		}
		if m.reconnected {
			m.reconnected = false
			m.remapIDs(msg.root)
		}
		if !m.loaded { // first load: start fully collapsed
			m.loaded = true
			msg.root.Walk(func(n *outline.Node) bool {
				if len(n.Children) > 0 && n.ID != "" {
					m.collapsed[n.ID] = true
				}
				return true
			})
		}
		m.setTree(msg.root)
		if m.byID[m.editID] != nil {
			m.editPending = false
		} else if (m.mode == modeEditTitle || m.mode == modeEditBody) && !m.editPending {
			m.mode = modeNormal
			m.status = "the node being edited was deleted"
		}
		return m, nil
	case errMsg:
		if st, ok := status.FromError(msg.err); ok {
			m.status = "error: " + st.Message()
		} else {
			m.status = "error: " + msg.err.Error()
		}
		return m, nil
	case selectMsg:
		m.selID = msg.id
		m.expandTo(msg.id)
		m.rebuildRows()
		return m, nil
	case insertedMsg:
		m.selID = msg.id
		var cmd tea.Cmd
		if msg.edit {
			cmd = m.startEditTitle(msg.id, "", true)
			m.editPending = true
		}
		// The tree may not have been refetched yet; select once it has.
		return m, tea.Batch(cmd, m.fetch)
	case actionsMsg:
		switch len(msg.names) {
		case 0:
			m.status = "no actions: add executables to " + msg.dir
		case 1:
			return m, m.startRun(msg.names[0])
		default:
			m.actions = msg.names
			m.mode = modePickAction
		}
		return m, nil
	case editorDoneMsg:
		defer os.Remove(msg.file)
		if msg.err != nil {
			return m, func() tea.Msg { return errMsg{msg.err} }
		}
		data, err := os.ReadFile(msg.file)
		if err != nil {
			return m, func() tea.Msg { return errMsg{err} }
		}
		return m, m.updateBody(msg.id, string(data))
	}

	switch m.mode {
	case modeEditTitle:
		return m.updateEditTitle(msg)
	case modeEditBody:
		return m.updateEditBody(msg)
	case modeSearch:
		return m.updateSearch(msg)
	case modePickAction:
		if k, ok := msg.(tea.KeyPressMsg); ok {
			m.mode = modeNormal
			if i := int(k.Code - '1'); k.Text != "" && i >= 0 && i < len(m.actions) {
				return m, m.startRun(m.actions[i])
			}
		}
		return m, nil
	case modeConfirmDelete:
		if k, ok := msg.(tea.KeyPressMsg); ok {
			m.mode = modeNormal
			m.status = ""
			if k.String() == "y" {
				return m, m.deleteSelected()
			}
		}
		return m, nil
	}
	if k, ok := msg.(tea.KeyPressMsg); ok {
		return m.updateNormal(k)
	}
	return m, nil
}

func (m *model) updateNormal(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	m.status = ""
	n := m.selected()
	switch k.String() {
	case "ctrl+c", "q":
		return m, tea.Quit
	case "?":
		m.showHelp = !m.showHelp
	case "/":
		return m, m.startSearch()
	case "n":
		m.jumpToMatch(1)
	case "N":
		m.jumpToMatch(-1)
	case "up", "k":
		m.selectRow(m.sel - 1)
	case "down", "j":
		m.selectRow(m.sel + 1)
	case "pgup":
		m.selectRow(m.sel - m.listHeight())
	case "pgdown":
		m.selectRow(m.sel + m.listHeight())
	case "home", "g":
		m.selectRow(0)
	case "end", "G":
		m.selectRow(len(m.rows) - 1)
	case "left", "h":
		if n == nil {
			break
		}
		if len(n.Children) > 0 && !m.collapsed[n.ID] {
			m.collapsed[n.ID] = true
			m.rebuildRows()
		} else if p := m.parent[n]; p != m.root {
			m.selID = p.ID
			m.rebuildRows()
		}
	case "right", "l":
		if n == nil || len(n.Children) == 0 {
			break
		}
		if m.collapsed[n.ID] {
			delete(m.collapsed, n.ID)
			m.rebuildRows()
		} else {
			m.selectRow(m.sel + 1)
		}
	case "space", "z":
		if n != nil && len(n.Children) > 0 {
			m.collapsed[n.ID] = !m.collapsed[n.ID]
			m.rebuildRows()
		}
	case "Z": // fold or unfold the selection and everything below it
		if n != nil && len(n.Children) > 0 {
			fold := !m.collapsed[n.ID]
			n.Walk(func(d *outline.Node) bool {
				if fold && len(d.Children) > 0 {
					m.collapsed[d.ID] = true
				} else {
					delete(m.collapsed, d.ID)
				}
				return true
			})
			m.rebuildRows()
		}
	case "enter", "o":
		return m, m.insertSibling(n, 1)
	case "O":
		return m, m.insertSibling(n, 0)
	case "a":
		if n == nil {
			return m, m.insertSibling(nil, 1)
		}
		delete(m.collapsed, n.ID)
		return m, m.insertNew(n.ID, -1)
	case "e", "i", "f2":
		if n != nil {
			return m, m.startEditTitle(n.ID, n.Title, false)
		}
	case "b":
		if n != nil {
			return m, m.startEditBody(n)
		}
	case "E":
		if n != nil {
			return m, m.externalEditor(n)
		}
	case "tab":
		return m, m.indent(n)
	case "shift+tab":
		return m, m.outdent(n)
	case "K", "alt+up", "ctrl+up":
		return m, m.shift(n, -1)
	case "J", "alt+down", "ctrl+down":
		return m, m.shift(n, 1)
	case "r":
		if n != nil {
			return m, m.listActions
		}
	case "X":
		if r := m.runs[m.selID]; r != nil && r.State == pb.RunState_RUN_STATE_RUNNING {
			id := r.Id
			return m, call(func(ctx context.Context) error {
				_, err := m.c.CancelRun(ctx, &pb.CancelRunRequest{Id: id})
				return err
			})
		}
	case "x", "delete":
		if n == nil {
			break
		}
		if len(n.Children) > 0 {
			count := -1
			n.Walk(func(*outline.Node) bool { count++; return true })
			m.mode = modeConfirmDelete
			m.status = fmt.Sprintf("Delete %q and %d descendant(s)? (y/N)", n.Title, count)
			return m, nil
		}
		return m, m.deleteSelected()
	}
	return m, nil
}

// insertSibling inserts an empty node next to n (after if offset is 1,
// before if 0) and starts editing it. With no selection it appends to the
// top level.
func (m *model) insertSibling(n *outline.Node, offset int) tea.Cmd {
	if n == nil {
		return m.insertNew("", -1)
	}
	p := m.parent[n]
	return m.insertNew(p.ID, indexIn(p, n)+offset)
}

func (m *model) insertNew(parentID string, index int) tea.Cmd {
	var idx *int32
	if index >= 0 {
		idx = proto.Int32(int32(index))
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		r, err := m.c.Insert(ctx, &pb.InsertRequest{Document: m.doc, ParentId: parentID, Index: idx,
			Content: &pb.InsertRequest_Nodes{Nodes: &pb.Nodes{Nodes: []*pb.Node{{}}}}})
		if err != nil {
			return errMsg{err}
		}
		return insertedMsg{id: r.Ids[0], edit: true}
	}
}

func (m *model) move(id, parentID string, index int) tea.Cmd {
	return call(func(ctx context.Context) error {
		_, err := m.c.Move(ctx, &pb.MoveRequest{Document: m.doc, Id: id, NewParentId: parentID, Index: proto.Int32(int32(index))})
		return err
	})
}

// indent makes n the last child of its previous sibling.
func (m *model) indent(n *outline.Node) tea.Cmd {
	if n == nil {
		return nil
	}
	p := m.parent[n]
	i := indexIn(p, n)
	if i <= 0 {
		return nil
	}
	prev := p.Children[i-1]
	delete(m.collapsed, prev.ID)
	return m.move(n.ID, prev.ID, len(prev.Children))
}

// outdent makes n the next sibling of its parent.
func (m *model) outdent(n *outline.Node) tea.Cmd {
	if n == nil || m.parent[n] == m.root {
		return nil
	}
	p := m.parent[n]
	gp := m.parent[p]
	return m.move(n.ID, gp.ID, indexIn(gp, p)+1)
}

// shift moves n up (-1) or down (+1) among its siblings.
func (m *model) shift(n *outline.Node, d int) tea.Cmd {
	if n == nil {
		return nil
	}
	p := m.parent[n]
	i := indexIn(p, n) + d
	if i < 0 || i >= len(p.Children) {
		return nil
	}
	return m.move(n.ID, p.ID, i)
}

func (m *model) deleteSelected() tea.Cmd { return m.deleteNode(m.selected()) }

// deleteNode deletes n, moving the selection to a neighbour.
func (m *model) deleteNode(n *outline.Node) tea.Cmd {
	if n == nil {
		return nil
	}
	// Select the next sibling, else the previous one, else the parent.
	p := m.parent[n]
	i := indexIn(p, n)
	switch {
	case i+1 < len(p.Children):
		m.selID = p.Children[i+1].ID
	case i > 0:
		m.selID = p.Children[i-1].ID
	default:
		m.selID = p.ID
	}
	id := n.ID
	return call(func(ctx context.Context) error {
		_, err := m.c.Delete(ctx, &pb.DeleteRequest{Document: m.doc, Id: id})
		return err
	})
}

func (m *model) listActions() tea.Msg {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := m.c.ListActions(ctx, &pb.ListActionsRequest{})
	if err != nil {
		return errMsg{err}
	}
	return actionsMsg{r.Names, r.Dir}
}

// startRun runs action on the selected node.
func (m *model) startRun(action string) tea.Cmd {
	id := m.selID
	return call(func(ctx context.Context) error {
		_, err := m.c.StartRun(ctx, &pb.StartRunRequest{Document: m.doc, NodeId: id, Action: action})
		return err
	})
}

func (m *model) startEditTitle(id, title string, isNew bool) tea.Cmd {
	m.mode = modeEditTitle
	m.editID = id
	m.editIsNew = isNew
	m.title.SetValue(title)
	m.title.CursorEnd()
	return m.title.Focus()
}

func (m *model) updateTitle(id, title string) tea.Cmd {
	return call(func(ctx context.Context) error {
		_, err := m.c.Update(ctx, &pb.UpdateRequest{Document: m.doc, Id: id, Title: &title})
		return err
	})
}

func (m *model) updateBody(id, body string) tea.Cmd {
	return call(func(ctx context.Context) error {
		_, err := m.c.Update(ctx, &pb.UpdateRequest{Document: m.doc, Id: id, Body: &body})
		return err
	})
}

func (m *model) updateEditTitle(msg tea.Msg) (tea.Model, tea.Cmd) {
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		var cmd tea.Cmd
		m.title, cmd = m.title.Update(msg)
		return m, cmd
	}
	id, value := m.editID, strings.TrimSpace(m.title.Value())
	n := m.byID[id]
	switch k.String() {
	case "esc":
		m.mode = modeNormal
		m.title.Blur()
		if m.editIsNew && value == "" {
			return m, m.deleteNode(n)
		}
		return m, m.updateTitle(id, value)
	case "enter":
		m.mode = modeNormal
		m.title.Blur()
		if m.editIsNew && value == "" {
			return m, m.deleteNode(n)
		}
		cmd := m.updateTitle(id, value)
		if m.editIsNew && n != nil {
			// Rapid entry: Enter on a new node starts another.
			return m, tea.Sequence(cmd, m.insertSibling(n, 1))
		}
		return m, cmd
	case "tab", "shift+tab":
		if n == nil {
			return m, nil
		}
		var mv tea.Cmd
		if k.String() == "tab" {
			mv = m.indent(n)
		} else {
			mv = m.outdent(n)
		}
		return m, tea.Sequence(m.updateTitle(id, value), mv)
	}
	var cmd tea.Cmd
	m.title, cmd = m.title.Update(msg)
	return m, cmd
}

func (m *model) startEditBody(n *outline.Node) tea.Cmd {
	m.mode = modeEditBody
	m.editID = n.ID
	m.body.SetValue(n.Body)
	m.body.SetWidth(m.rightWidth())
	m.body.SetHeight(m.listHeight() - 3)
	return m.body.Focus()
}

func (m *model) updateEditBody(msg tea.Msg) (tea.Model, tea.Cmd) {
	if k, ok := msg.(tea.KeyPressMsg); ok {
		switch k.String() {
		case "esc", "ctrl+s":
			m.mode = modeNormal
			m.body.Blur()
			return m, m.updateBody(m.editID, m.body.Value())
		case "ctrl+c":
			m.mode = modeNormal
			m.body.Blur()
			m.status = "body edit cancelled"
			return m, nil
		}
	}
	var cmd tea.Cmd
	m.body, cmd = m.body.Update(msg)
	return m, cmd
}

func (m *model) externalEditor(n *outline.Node) tea.Cmd {
	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		editor = "vi"
	}
	f, err := os.CreateTemp("", "treecle-*.md")
	if err != nil {
		return func() tea.Msg { return errMsg{err} }
	}
	_, err = f.WriteString(n.Body)
	f.Close()
	if err != nil {
		return func() tea.Msg { return errMsg{err} }
	}
	id, name := n.ID, f.Name()
	args := strings.Fields(editor)
	cmd := exec.Command(args[0], append(args[1:], name)...)
	return tea.ExecProcess(cmd, func(err error) tea.Msg {
		return editorDoneMsg{id: id, file: name, err: err}
	})
}

// View.

var (
	styleSel     = lipgloss.NewStyle().Reverse(true)
	styleDim     = lipgloss.NewStyle().Faint(true)
	styleBold    = lipgloss.NewStyle().Bold(true)
	styleStatus  = lipgloss.NewStyle().Faint(true)
	styleErr     = lipgloss.NewStyle().Foreground(lipgloss.Red)
	styleDivider = lipgloss.NewStyle().Faint(true)
	styleRun     = lipgloss.NewStyle().Foreground(lipgloss.Yellow)
)

func (m *model) leftWidth() int  { return max(10, m.width*55/100) }
func (m *model) rightWidth() int { return max(1, m.width-m.leftWidth()-3) }

func (m *model) View() tea.View {
	h := m.listHeight()
	lw := m.leftWidth()

	var left []string
	for i := m.offset; i < len(m.rows) && i < m.offset+h; i++ {
		r := m.rows[i]
		n := r.node
		marker := "• "
		if len(n.Children) > 0 {
			if !m.expanded(n) {
				marker = "▸ "
			} else {
				marker = "▾ "
			}
		}
		prefix := strings.Repeat("  ", r.depth) + marker
		var line string
		if m.mode == modeEditTitle && n.ID == m.editID {
			m.title.SetWidth(max(5, lw-lipgloss.Width(prefix)-1))
			line = prefix + m.title.View()
		} else {
			title := n.Title
			switch {
			case title == "":
				title = styleDim.Render("(untitled)")
			case m.filtering() && m.matches[n.ID]:
				title = highlight(title, m.terms)
			case m.filtering(): // an ancestor of a match
				title = styleDim.Render(title)
			}
			line = prefix + title
			if n.Body != "" {
				if m.filtering() && m.matches[n.ID] && containsAny(n.Body, m.terms) {
					line += " " + styleMatch.Render("≡")
				} else {
					line += styleDim.Render(" ≡")
				}
			}
			if r := m.runs[n.ID]; r != nil {
				switch r.State {
				case pb.RunState_RUN_STATE_RUNNING:
					line += styleRun.Render(" ⟳ " + r.Action)
				case pb.RunState_RUN_STATE_FAILED:
					line += styleErr.Render(" ✗ " + r.Action)
				}
			}
			if len(n.Children) > 0 && !m.expanded(n) {
				count := -1
				n.Walk(func(*outline.Node) bool { count++; return true })
				line += styleDim.Render(fmt.Sprintf(" (%d)", count))
			}
			line = ansi.Truncate(line, lw, "…")
			if i == m.sel {
				line = styleSel.Render(ansi.Strip(line) + strings.Repeat(" ", max(0, lw-ansi.StringWidth(line))))
			}
		}
		left = append(left, line)
	}
	switch {
	case len(m.rows) > 0:
	case m.filtering():
		left = append(left, styleDim.Render("No matches."))
	default:
		left = append(left, styleDim.Render("Empty outline. Press Enter to add a node."))
	}
	leftPane := lipgloss.NewStyle().Width(lw).Height(h).MaxHeight(h).Render(strings.Join(left, "\n"))

	divider := styleDivider.Render(strings.TrimSuffix(strings.Repeat("│\n", h), "\n"))
	rightPane := lipgloss.NewStyle().Width(m.rightWidth()).Height(h).MaxHeight(h).PaddingLeft(1).
		Render(m.detail())

	main := lipgloss.JoinHorizontal(lipgloss.Top, leftPane, " ", divider, rightPane)

	statusLine := m.status
	switch {
	case m.disconnected:
		statusLine = styleErr.Render("disconnected from server; reconnecting… (changes are not saved)")
	case strings.HasPrefix(statusLine, "error:"):
		statusLine = styleErr.Render(statusLine)
	case statusLine != "":
	case m.mode == modeEditTitle:
		statusLine = styleStatus.Render("Enter: save (new node: save and add another) · Tab/Shift-Tab: indent/outdent · Esc: save")
	case m.mode == modePickAction:
		statusLine = styleStatus.Render("Press a number to run an action · any other key: cancel")
	case m.mode == modeEditBody:
		statusLine = styleStatus.Render("Esc or Ctrl-S: save · Ctrl-C: cancel")
	case m.mode == modeSearch:
		m.search.SetWidth(min(ansi.StringWidth(m.search.Value())+1, max(10, m.width/2)))
		hint := "type to search titles and text"
		if m.filtering() {
			hint = fmt.Sprintf("%d match", len(m.matches))
			if len(m.matches) != 1 {
				hint += "es"
			}
		}
		statusLine = "/" + m.search.View() + styleStatus.Render("  "+hint+" · ↑↓ next/previous · Enter: go there · Esc: cancel")
	case m.showHelp:
		statusLine = styleStatus.Render("? close help")
	default:
		statusLine = styleStatus.Render(filepath.Base(m.doc) + " · ? help")
	}
	statusLine = ansi.Truncate(statusLine, m.width, "…")

	v := tea.NewView(main + "\n" + statusLine)
	v.AltScreen = true
	v.WindowTitle = filepath.Base(m.doc) + " — treecle"
	return v
}

var helpText = [][2]string{
	{"j k ↑ ↓", "move"},
	{"h l ← →", "collapse / expand, parent / child"},
	{"Space z", "toggle fold"},
	{"Z", "toggle fold of whole subtree"},
	{"g G", "first / last"},
	{"/", "search; then n N next / previous"},
	{"Enter o", "new sibling below"},
	{"O", "new sibling above"},
	{"a", "new child"},
	{"e", "edit title"},
	{"b", "edit body here (Esc saves)"},
	{"E", "edit body in $EDITOR"},
	{"Tab S-Tab", "indent / outdent"},
	{"K J", "move up / down"},
	{"r", "run an action on the node"},
	{"X", "cancel the node's running action"},
	{"x", "delete"},
	{"q", "quit"},
}

func (m *model) detail() string {
	if m.showHelp && m.mode == modeNormal {
		var b strings.Builder
		b.WriteString(styleBold.Render("Keys") + "\n\n")
		for _, h := range helpText {
			fmt.Fprintf(&b, "%-10s %s\n", h[0], styleDim.Render(h[1]))
		}
		return b.String()
	}
	if m.mode == modeEditBody {
		n := m.byID[m.editID]
		title := ""
		if n != nil {
			title = n.Title
		}
		return styleBold.Render(title) + "\n\n" + m.body.View()
	}
	if m.mode == modePickAction {
		var b strings.Builder
		b.WriteString(styleBold.Render("Run action") + "\n\n")
		for i, a := range m.actions {
			if i < 9 {
				fmt.Fprintf(&b, "%d  %s\n", i+1, a)
			}
		}
		return b.String()
	}
	n := m.selected()
	if n == nil {
		return ""
	}
	var crumbs []string
	for p := m.parent[n]; p != nil && p != m.root; p = m.parent[p] {
		crumbs = append([]string{p.Title}, crumbs...)
	}
	var b strings.Builder
	if len(crumbs) > 0 {
		b.WriteString(styleDim.Render(strings.Join(crumbs, " › ")) + "\n")
	}
	b.WriteString(styleBold.Render(n.Title) + styleDim.Render("  #"+n.ID) + "\n\n")
	if n.Body == "" {
		b.WriteString(styleDim.Render("(no text — press b to edit, E for $EDITOR)"))
	} else if m.filtering() {
		b.WriteString(highlight(n.Body, m.terms))
	} else {
		b.WriteString(n.Body)
	}
	if r := m.runs[n.ID]; r != nil {
		b.WriteString("\n\n" + styleDim.Render(strings.Repeat("─", 20)) + "\n")
		b.WriteString(runSummary(r))
	}
	return b.String()
}

func runSummary(r *pb.Run) string {
	started := time.UnixMilli(r.StartedUnixMs)
	var head string
	switch r.State {
	case pb.RunState_RUN_STATE_RUNNING:
		head = styleRun.Render(fmt.Sprintf("⟳ %s running since %s", r.Action, started.Format("15:04:05"))) +
			styleDim.Render(" (X cancels)")
	case pb.RunState_RUN_STATE_FAILED:
		head = styleErr.Render("✗ " + r.Action + " failed")
	case pb.RunState_RUN_STATE_CANCELLED:
		head = styleDim.Render(r.Action + " cancelled")
	default:
		d := time.UnixMilli(r.DoneUnixMs).Sub(started).Round(time.Second)
		head = styleDim.Render(fmt.Sprintf("✓ %s finished in %s", r.Action, d))
	}
	out := strings.TrimSpace(r.Output)
	if out == "" {
		return head
	}
	lines := strings.Split(out, "\n")
	if len(lines) > 8 {
		lines = lines[len(lines)-8:]
	}
	return head + "\n" + styleDim.Render(strings.Join(lines, "\n"))
}
