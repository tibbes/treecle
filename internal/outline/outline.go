// Package outline defines treecle's in-memory tree and its Markdown
// representation.
//
// # Format
//
// A document is a sequence of ATX headings. Each heading is a node; the
// number of '#' characters gives its depth (deeper than 6 is allowed). The
// text between a heading and the next heading is the node's body, which is
// ordinary Markdown. Text before the first heading is the body of the
// (untitled) document root.
//
// A heading may end with an attribute block:
//
//	## Title {#k3f9 +4}
//
// "#k3f9" is the node's stable ID and "+4" says that the node has 4 children
// which are not included in this view. Either part may be absent. An empty
// block "{}" is permitted and means "no attributes"; it is emitted only when
// a title would otherwise itself end in something that looks like attributes.
//
// The rules for recognising headings are deliberately simpler than
// CommonMark, so that they are easy to state and implement:
//
//   - A heading line starts at column 0 with one or more '#' followed by a
//     space, a tab, or the end of the line.
//   - Lines inside a fenced code block are never headings. A fence opens on
//     a line consisting of optional leading whitespace (any amount) followed
//     by three or more '`' or '~' (a backtick fence's info string may not
//     contain a backtick). It closes on a line with optional leading
//     whitespace, at least as many of the same character, and nothing but
//     whitespace after them.
//   - Setext headings ("Title\n=====") are not headings; they are body text.
//
// If a heading is more than one level deeper than its parent, it becomes a
// child of the nearest shallower heading, so input with skipped levels is
// accepted. Output always uses consecutive levels.
package outline

import (
	"regexp"
	"strconv"
	"strings"
)

// Node is a node in an outline. The root of a document is a Node with an
// empty ID and Title; its Body is the document preamble.
type Node struct {
	ID    string
	Title string
	Body  string
	// Hidden is the number of children that exist but are omitted from this
	// copy of the tree. It is only meaningful for views (partial copies); a
	// node with Hidden > 0 has no Children.
	Hidden   int
	Children []*Node
}

// Clone returns a deep copy of n.
func (n *Node) Clone() *Node {
	if n == nil {
		return nil
	}
	c := *n
	c.Children = make([]*Node, len(n.Children))
	for i, ch := range n.Children {
		c.Children[i] = ch.Clone()
	}
	if len(n.Children) == 0 {
		c.Children = nil
	}
	return &c
}

// Walk calls f for n and every descendant, in document order. If f returns
// false, the descendants of that node are skipped.
func (n *Node) Walk(f func(*Node) bool) {
	if !f(n) {
		return
	}
	for _, c := range n.Children {
		c.Walk(f)
	}
}

// Equal reports whether a and b are structurally identical.
func Equal(a, b *Node) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.ID != b.ID || a.Title != b.Title || a.Body != b.Body || a.Hidden != b.Hidden ||
		len(a.Children) != len(b.Children) {
		return false
	}
	for i := range a.Children {
		if !Equal(a.Children[i], b.Children[i]) {
			return false
		}
	}
	return true
}

var idRE = regexp.MustCompile(`^[a-z0-9]+$`)

// ValidID reports whether s is syntactically a valid node ID.
func ValidID(s string) bool { return idRE.MatchString(s) }

// headingLevel returns the level of a heading line and the text after the
// '#'s, or ok=false if line is not a heading.
func headingLevel(line string) (level int, rest string, ok bool) {
	for level < len(line) && line[level] == '#' {
		level++
	}
	if level == 0 {
		return 0, "", false
	}
	if level == len(line) {
		return level, "", true
	}
	if c := line[level]; c != ' ' && c != '\t' {
		return 0, "", false
	}
	return level, line[level+1:], true
}

func isBlank(s string) bool { return strings.Trim(s, " \t") == "" }

func trimWS(s string) string { return strings.Trim(s, " \t") }

// fence tracks fenced code blocks while scanning.
type fence struct {
	ch byte // 0 when not in a fence
	n  int
}

// open reports whether line opens a fence, and if so records it.
func (f *fence) open(line string) bool {
	s := strings.TrimLeft(line, " \t")
	if len(s) < 3 || (s[0] != '`' && s[0] != '~') {
		return false
	}
	ch := s[0]
	n := 0
	for n < len(s) && s[n] == ch {
		n++
	}
	if n < 3 {
		return false
	}
	if ch == '`' && strings.IndexByte(s[n:], '`') >= 0 {
		return false
	}
	f.ch, f.n = ch, n
	return true
}

// close reports whether line closes the current fence, and if so clears it.
func (f *fence) close(line string) bool {
	s := strings.TrimLeft(line, " \t")
	n := 0
	for n < len(s) && s[n] == f.ch {
		n++
	}
	if n < f.n || !isBlank(s[n:]) {
		return false
	}
	f.ch, f.n = 0, 0
	return true
}

func (f *fence) closer() string { return strings.Repeat(string(f.ch), f.n) }

var attrRE = regexp.MustCompile(`(?:^|[ \t])\{([^{}]*)\}$`)

// parseAttrs splits a heading's text into title and attributes. ok is false
// if the text does not end in a valid attribute block, in which case the
// whole text is the title.
func parseAttrs(text string) (title, id string, hidden int, ok bool) {
	m := attrRE.FindStringSubmatchIndex(text)
	if m == nil {
		return text, "", 0, false
	}
	for _, tok := range strings.Fields(text[m[2]:m[3]]) {
		switch {
		case tok[0] == '#' && id == "" && ValidID(tok[1:]):
			id = tok[1:]
		case tok[0] == '+' && hidden == 0 && len(tok) >= 2 && len(tok) <= 10 && tok[1] != '0':
			h, err := strconv.Atoi(tok[1:])
			if err != nil || h <= 0 {
				return text, "", 0, false
			}
			hidden = h
		default:
			return text, "", 0, false
		}
	}
	return trimWS(text[:m[0]]), id, hidden, true
}

// Parse parses a Markdown document into a tree. It never fails: any input
// is a valid document. Invalid UTF-8 is replaced with U+FFFD. The returned root has an empty ID and Title.
//
// Bodies in the result always satisfy ValidBody: if the document ends
// inside a fenced code block, a closing fence is added.
func Parse(src string) *Node {
	src = strings.ToValidUTF8(src, "\uFFFD")
	src = strings.ReplaceAll(src, "\r\n", "\n")
	src = strings.ReplaceAll(src, "\r", "\n")
	lines := strings.Split(src, "\n")

	root := &Node{}
	type frame struct {
		level int
		node  *Node
	}
	stack := []frame{{0, root}}
	var body []string
	var f fence

	flush := func() {
		cur := stack[len(stack)-1].node
		if f.ch != 0 {
			body = append(body, f.closer())
			f = fence{}
		}
		cur.Body = joinBody(body)
		body = body[:0]
	}

	for _, line := range lines {
		if f.ch != 0 {
			f.close(line)
			body = append(body, line)
			continue
		}
		if level, rest, ok := headingLevel(line); ok {
			flush()
			title, id, hidden, _ := parseAttrs(trimWS(rest))
			n := &Node{ID: id, Title: title, Hidden: hidden}
			for stack[len(stack)-1].level >= level {
				stack = stack[:len(stack)-1]
			}
			p := stack[len(stack)-1].node
			p.Children = append(p.Children, n)
			stack = append(stack, frame{level, n})
			continue
		}
		f.open(line)
		body = append(body, line)
	}
	flush()
	return root
}

// joinBody joins lines, dropping leading and trailing blank lines.
func joinBody(lines []string) string {
	i, j := 0, len(lines)
	for i < j && isBlank(lines[i]) {
		i++
	}
	for j > i && isBlank(lines[j-1]) {
		j--
	}
	return strings.Join(lines[i:j], "\n")
}

// Format renders a document. The root's Body is written as the preamble and
// its children become level-1 headings. The root's ID, Title and Hidden are
// ignored.
func Format(root *Node) string {
	var b strings.Builder
	if root.Body != "" {
		b.WriteString(root.Body)
		b.WriteByte('\n')
	}
	for _, c := range root.Children {
		formatNode(&b, c, 1)
	}
	return b.String()
}

// FormatSubtree renders n as a document whose single top-level heading is n.
func FormatSubtree(n *Node) string {
	return Format(&Node{Children: []*Node{n}})
}

// Heading returns the heading line for n at the given level, without a
// trailing newline.
func Heading(n *Node, level int) string {
	var b strings.Builder
	b.WriteString(strings.Repeat("#", level))
	if n.Title != "" {
		b.WriteByte(' ')
		b.WriteString(n.Title)
	}
	var attrs []string
	if n.ID != "" {
		attrs = append(attrs, "#"+n.ID)
	}
	if n.Hidden > 0 {
		attrs = append(attrs, "+"+strconv.Itoa(n.Hidden))
	}
	if len(attrs) > 0 {
		b.WriteString(" {" + strings.Join(attrs, " ") + "}")
	} else if _, _, _, ok := parseAttrs(n.Title); ok {
		b.WriteString(" {}")
	}
	return b.String()
}

func formatNode(b *strings.Builder, n *Node, level int) {
	if b.Len() > 0 {
		b.WriteByte('\n')
	}
	b.WriteString(Heading(n, level))
	b.WriteByte('\n')
	if n.Body != "" {
		b.WriteByte('\n')
		b.WriteString(n.Body)
		b.WriteByte('\n')
	}
	for _, c := range n.Children {
		formatNode(b, c, level+1)
	}
}
