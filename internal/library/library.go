// Package library holds the outline documents a server has open. A
// Document is loaded when a client first opens it and dropped from memory
// when the last client releases it; every change is saved as it is made,
// so dropping a document loses nothing (except its node IDs, which are not
// persisted).
package library

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// pollInterval is how often open documents are checked for changes made
// outside treecle.
const pollInterval = time.Second

// Library is the set of open documents. It is safe for concurrent use.
type Library struct {
	mu   sync.Mutex
	docs map[string]*entry
}

type entry struct {
	doc  *Document
	refs int
	stop chan struct{}
}

// New returns an empty library.
func New() *Library {
	return &Library{docs: map[string]*entry{}}
}

// Canonical returns the canonical form of an absolute document path, with
// symbolic links resolved, so that different paths to the same file name
// the same document. The file need not exist, but its directory must.
func Canonical(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%w: document path must be absolute: %q", ErrInvalid, path)
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	} else if errors.Is(err, os.ErrNotExist) {
		dir, err := filepath.EvalSymlinks(filepath.Dir(path))
		if err != nil {
			return "", fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		path = filepath.Join(dir, filepath.Base(path))
	} else {
		return "", err
	}
	if info, err := os.Stat(path); err == nil && !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %s is not a regular file", ErrInvalid, path)
	}
	return path, nil
}

// Open returns the document at path (see Canonical), loading it if it is
// not already open. The caller must call release when it no longer needs
// the document; it is dropped from memory when every user has done so.
func (l *Library) Open(path string) (doc *Document, release func(), err error) {
	path, err = Canonical(path)
	if err != nil {
		return nil, nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.docs[path]
	if e == nil {
		d, err := openDocument(path)
		if err != nil {
			return nil, nil, err
		}
		e = &entry{doc: d, stop: make(chan struct{})}
		l.docs[path] = e
		go poll(d, e.stop)
	}
	e.refs++
	var once sync.Once
	return e.doc, func() { once.Do(func() { l.release(path, e) }) }, nil
}

func (l *Library) release(path string, e *entry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e.refs--
	if e.refs == 0 {
		close(e.stop)
		delete(l.docs, path)
	}
}

// Use calls f with the document at path, opening it for the duration.
func (l *Library) Use(path string, f func(*Document) error) error {
	d, release, err := l.Open(path)
	if err != nil {
		return err
	}
	defer release()
	return f(d)
}

// Paths reports the paths of the documents currently open.
func (l *Library) Paths() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var paths []string
	for p := range l.docs {
		paths = append(paths, p)
	}
	return paths
}

// poll reloads d when its file changes, so that subscribers see changes
// made outside treecle without waiting for the next request.
func poll(d *Document, stop <-chan struct{}) {
	t := time.NewTicker(pollInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			_ = d.Sync() // errors resurface on the next request
		}
	}
}
