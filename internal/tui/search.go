package tui

// Search filters the outline as the query is typed. The TUI already holds
// the whole tree, so it searches locally on every keystroke rather than
// asking the server.

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/tibbes/treecle/internal/outline"
)

var styleMatch = lipgloss.NewStyle().Bold(true).Underline(true)

// searchTerms splits a query into lowercase words; a node matches when its
// title and body together contain all of them, in any order.
func searchTerms(query string) []string { return strings.Fields(strings.ToLower(query)) }

func nodeMatches(n *outline.Node, terms []string) bool {
	if len(terms) == 0 {
		return false
	}
	text := strings.ToLower(n.Title + "\n" + n.Body)
	for _, t := range terms {
		if !strings.Contains(text, t) {
			return false
		}
	}
	return true
}

func containsAny(s string, terms []string) bool {
	s = strings.ToLower(s)
	for _, t := range terms {
		if strings.Contains(s, t) {
			return true
		}
	}
	return false
}

// highlight marks the occurrences of terms in s.
func highlight(s string, terms []string) string {
	lower := strings.ToLower(s)
	if len(terms) == 0 || len(lower) != len(s) { // lowercasing moved byte offsets
		return s
	}
	mark := make([]bool, len(s))
	for _, t := range terms {
		for i := 0; ; {
			j := strings.Index(lower[i:], t)
			if j < 0 {
				break
			}
			for k := i + j; k < i+j+len(t); k++ {
				mark[k] = true
			}
			i += j + len(t)
		}
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		j := i
		for j < len(s) && mark[j] == mark[i] {
			j++
		}
		if !mark[i] {
			b.WriteString(s[i:j])
		} else {
			// Style line by line: lipgloss pads multi-line blocks.
			lines := strings.Split(s[i:j], "\n")
			for k, l := range lines {
				if l != "" {
					lines[k] = styleMatch.Render(l)
				}
			}
			b.WriteString(strings.Join(lines, "\n"))
		}
		i = j
	}
	return b.String()
}

// filtering reports whether the outline is showing search results.
func (m *model) filtering() bool { return m.mode == modeSearch && len(m.terms) > 0 }

// findMatches records which nodes match the search, and which are
// ancestors of a match (shown for context, and expanded).
func (m *model) findMatches() {
	m.matches, m.onPath = map[string]bool{}, map[string]bool{}
	var rec func(n *outline.Node) bool
	rec = func(n *outline.Node) (found bool) {
		for _, c := range n.Children {
			if rec(c) {
				found = true
			}
		}
		if found {
			m.onPath[n.ID] = true
		}
		if n != m.root && nodeMatches(n, m.terms) {
			m.matches[n.ID] = true
			found = true
		}
		return found
	}
	rec(m.root)
}

// matchRow returns the next row after from, in direction dir, that is a
// match, or -1.
func (m *model) matchRow(from, dir int) int {
	for i := from + dir; i >= 0 && i < len(m.rows); i += dir {
		if m.matches[m.rows[i].node.ID] {
			return i
		}
	}
	return -1
}

func (m *model) startSearch() tea.Cmd {
	m.mode = modeSearch
	m.status = ""
	m.searchFrom = m.selID
	m.search.SetValue("")
	m.setQuery("")
	return m.search.Focus()
}

func (m *model) setQuery(q string) {
	m.terms = searchTerms(q)
	if len(m.terms) == 0 {
		m.selID = m.searchFrom
	}
	m.rebuildRows()
}

// endSearch returns to the normal outline with id selected and visible.
func (m *model) endSearch(id string) {
	m.mode = modeNormal
	m.search.Blur()
	m.terms, m.matches, m.onPath = nil, nil, nil
	m.selID = id
	m.expandTo(id)
	m.rebuildRows()
}

func (m *model) updateSearch(msg tea.Msg) (tea.Model, tea.Cmd) {
	if k, ok := msg.(tea.KeyPressMsg); ok {
		switch k.String() {
		case "esc", "ctrl+c":
			m.endSearch(m.searchFrom)
			return m, nil
		case "enter":
			id := m.searchFrom
			if m.matches[m.selID] {
				id = m.selID
			}
			if len(m.terms) > 0 {
				m.lastQuery = m.search.Value()
			}
			m.endSearch(id)
			return m, nil
		case "up", "ctrl+p", "shift+tab":
			if i := m.matchRow(m.sel, -1); i >= 0 {
				m.selectRow(i)
			}
			return m, nil
		case "down", "ctrl+n", "tab":
			if i := m.matchRow(m.sel, 1); i >= 0 {
				m.selectRow(i)
			}
			return m, nil
		}
	}
	old := m.search.Value()
	var cmd tea.Cmd
	m.search, cmd = m.search.Update(msg)
	if q := m.search.Value(); q != old {
		m.setQuery(q)
	}
	return m, cmd
}

// jumpToMatch selects the next (dir 1) or previous (dir -1) node, in
// document order, matching the last search, unfolding to show it.
func (m *model) jumpToMatch(dir int) {
	terms := searchTerms(m.lastQuery)
	if len(terms) == 0 {
		m.status = "no search yet: press / to search"
		return
	}
	var order []*outline.Node
	m.root.Walk(func(n *outline.Node) bool {
		if n != m.root {
			order = append(order, n)
		}
		return true
	})
	cur := -1
	var hits []int
	for i, n := range order {
		if n.ID == m.selID {
			cur = i
		}
		if nodeMatches(n, terms) {
			hits = append(hits, i)
		}
	}
	if len(hits) == 0 {
		m.status = fmt.Sprintf("no matches for %q", m.lastQuery)
		return
	}
	// The first hit after cur (dir 1) or the last before it (dir -1), wrapping.
	k := 0
	if dir > 0 {
		for k < len(hits) && hits[k] <= cur {
			k++
		}
		k %= len(hits)
	} else {
		k = len(hits) - 1
		for k >= 0 && hits[k] >= cur {
			k--
		}
		if k < 0 {
			k = len(hits) - 1
		}
	}
	id := order[hits[k]].ID
	m.selID = id
	m.expandTo(id)
	m.rebuildRows()
	m.status = fmt.Sprintf("/%s: %d of %d", m.lastQuery, k+1, len(hits))
}
