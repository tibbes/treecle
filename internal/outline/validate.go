package outline

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// ValidTitle reports an error if s cannot be a node title, i.e. if
// formatting and re-parsing it would not reproduce it.
func ValidTitle(s string) error {
	if !utf8.ValidString(s) {
		return errors.New("title is not valid UTF-8")
	}
	if strings.ContainsAny(s, "\r\n") {
		return errors.New("title contains a newline")
	}
	if trimWS(s) != s {
		return errors.New("title has leading or trailing whitespace")
	}
	return nil
}

// NormalizeTitle converts s into a valid title.
func NormalizeTitle(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
	return trimWS(s)
}

// ValidBody reports an error if s cannot be a node body, i.e. if
// formatting and re-parsing it would not reproduce it.
func ValidBody(s string) error {
	if !utf8.ValidString(s) {
		return errors.New("body is not valid UTF-8")
	}
	if strings.ContainsRune(s, '\r') {
		return errors.New("body contains a carriage return")
	}
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	if isBlank(lines[0]) || isBlank(lines[len(lines)-1]) {
		return errors.New("body has leading or trailing blank lines")
	}
	var f fence
	for i, line := range lines {
		if f.ch != 0 {
			f.close(line)
			continue
		}
		if _, _, ok := headingLevel(line); ok {
			return fmt.Errorf("body line %d is a heading", i+1)
		}
		f.open(line)
	}
	if f.ch != 0 {
		return errors.New("body ends inside a fenced code block")
	}
	return nil
}

// NormalizeBody converts s into a valid body: invalid UTF-8 is replaced,
// line endings are normalised, leading and trailing blank lines are
// removed, lines that would be parsed as headings are escaped with a
// backslash, and an unclosed code fence is closed.
//
// Use this for rich text that is known to be a single node's body. Text
// whose headings should become child nodes should be passed to Parse
// instead.
func NormalizeBody(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	var f fence
	for i, line := range lines {
		if f.ch != 0 {
			f.close(line)
			continue
		}
		if _, _, ok := headingLevel(line); ok {
			lines[i] = `\` + line
			continue
		}
		f.open(line)
	}
	if f.ch != 0 {
		lines = append(lines, f.closer())
	}
	return joinBody(lines)
}
