// Package actions runs external programs ("actions") on outline nodes.
//
// An action is any executable file in the actions directory; its file name
// is the action's name. treecle deliberately knows nothing about what an
// action does. It starts the process with:
//
//   - stdin: the node's ancestor path and subtree, as treecle Markdown;
//   - environment: a fixed base (see BaseEnv), plus TREECLE (path of the
//     treecle executable), TREECLE_SOCKET, TREECLE_DOCUMENT, TREECLE_NODE_ID
//     and TREECLE_ACTION;
//   - working directory: the document's directory.
//
// The environment does not depend on how or where the server was started.
//
// The action writes any results back itself (e.g. `"$TREECLE" insert
// "$TREECLE_NODE_ID"`, or via `treecle mcp`). treecle tracks only the
// process: whether it is running, how it ended, and the tail of its
// combined output. An action that merely triggers work elsewhere should
// exit as soon as it has done so.
package actions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// State is the state of a run.
type State int

const (
	Running State = iota + 1
	Succeeded
	Failed
	Cancelled
)

func (s State) String() string {
	switch s {
	case Running:
		return "running"
	case Succeeded:
		return "succeeded"
	case Failed:
		return "failed"
	case Cancelled:
		return "cancelled"
	}
	return "unknown"
}

// Run is one execution of an action.
type Run struct {
	ID            int64
	Document      string
	NodeID        string
	Action        string
	State         State
	Started, Done time.Time
	// Output is the tail of the process's combined stdout and stderr,
	// followed by an error description if it failed.
	Output string
}

const (
	maxOutput   = 16 << 10
	maxFinished = 200
)

// Runner starts and tracks action processes. It is safe for concurrent use.
type Runner struct {
	dir string
	env []string
	// input returns the text given to an action on stdin.
	input func(document, nodeID string) (string, error)

	mu     sync.Mutex
	runs   map[int64]*run
	nextID int64
	subs   map[chan struct{}]struct{}
	wg     sync.WaitGroup
}

type run struct {
	Run
	cancel context.CancelFunc
	out    tailBuffer
}

// basePath is the PATH given to actions.
const basePath = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"

// BaseEnv returns the environment actions start from: HOME, USER, LOGNAME
// and SHELL from the user database, and a fixed PATH (~/.local/bin, then
// Homebrew's and the system's directories). Actions that need more should
// set it up themselves.
func BaseEnv() ([]string, error) {
	u, err := user.Current()
	if err != nil {
		return nil, err
	}
	env := []string{
		"HOME=" + u.HomeDir,
		"USER=" + u.Username,
		"LOGNAME=" + u.Username,
		"PATH=" + filepath.Join(u.HomeDir, ".local", "bin") + ":" + basePath,
	}
	if sh := loginShell(u.Username); sh != "" {
		env = append(env, "SHELL="+sh)
	}
	return env, nil
}

// loginShell looks up the user's shell, or returns "".
func loginShell(username string) string {
	out, err := exec.Command("/usr/bin/dscl", ".", "-read", "/Users/"+username, "UserShell").Output()
	if err == nil {
		if f := strings.Fields(string(out)); len(f) == 2 {
			return f[1]
		}
	}
	out, err = exec.Command("getent", "passwd", username).Output()
	if err == nil {
		if f := strings.Split(strings.TrimSpace(string(out)), ":"); len(f) == 7 {
			return f[6]
		}
	}
	return ""
}

// NewRunner returns a runner for the executables in dir. env is each
// action's base environment, and input supplies its stdin.
func NewRunner(dir string, env []string, input func(document, nodeID string) (string, error)) *Runner {
	return &Runner{dir: dir, env: env, input: input, runs: map[int64]*run{}, subs: map[chan struct{}]struct{}{}}
}

// Dir returns the actions directory.
func (r *Runner) Dir() string { return r.dir }

// Actions lists the available action names. A missing directory has none.
func (r *Runner) Actions() ([]string, error) {
	entries, err := os.ReadDir(r.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		info, err := os.Stat(filepath.Join(r.dir, e.Name())) // follow symlinks
		if err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// Subscribe returns a channel that is signalled when runs change.
func (r *Runner) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	r.mu.Lock()
	r.subs[ch] = struct{}{}
	r.mu.Unlock()
	return ch, func() {
		r.mu.Lock()
		delete(r.subs, ch)
		r.mu.Unlock()
	}
}

// notify must be called with r.mu held.
func (r *Runner) notify() {
	for ch := range r.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Start starts action on nodeID in document (an absolute path). done, if
// not nil, is called when the run has finished, or if it fails to start.
func (r *Runner) Start(action, document, nodeID string, done func()) (_ Run, err error) {
	if done != nil {
		defer func() {
			if err != nil {
				done()
			}
		}()
	}
	names, err := r.Actions()
	if err != nil {
		return Run{}, err
	}
	found := false
	for _, n := range names {
		found = found || n == action
	}
	if !found {
		return Run{}, fmt.Errorf("no action %q in %s", action, r.dir)
	}
	stdin, err := r.input(document, nodeID)
	if err != nil {
		return Run{}, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, filepath.Join(r.dir, action))
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Dir = filepath.Dir(document)
	cmd.Env = append(append([]string(nil), r.env...),
		"TREECLE_DOCUMENT="+document, "TREECLE_NODE_ID="+nodeID, "TREECLE_ACTION="+action)
	// Run in its own process group so cancelling also stops its children.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second

	r.mu.Lock()
	r.nextID++
	ru := &run{Run: Run{ID: r.nextID, Document: document, NodeID: nodeID, Action: action, State: Running, Started: time.Now()}, cancel: cancel}
	ru.out.mu = &r.mu
	cmd.Stdout = &ru.out
	cmd.Stderr = &ru.out
	r.mu.Unlock()

	if err := cmd.Start(); err != nil {
		cancel()
		return Run{}, err
	}
	r.mu.Lock()
	r.runs[ru.ID] = ru
	r.prune()
	r.notify()
	snapshot := ru.snapshot()
	r.mu.Unlock()

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		if done != nil {
			defer done() // runs after r.mu is unlocked
		}
		err := cmd.Wait()
		r.mu.Lock()
		defer r.mu.Unlock()
		ru.Done = time.Now()
		switch {
		case ru.State == Cancelled:
		case err != nil:
			ru.State = Failed
			ru.out.writeLocked([]byte("\n[" + err.Error() + "]"))
		default:
			ru.State = Succeeded
		}
		cancel()
		r.notify()
	}()
	return snapshot, nil
}

// Cancel stops a running run.
func (r *Runner) Cancel(id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	ru := r.runs[id]
	if ru == nil {
		return fmt.Errorf("no run %d", id)
	}
	if ru.State != Running {
		return fmt.Errorf("run %d is not running", id)
	}
	ru.State = Cancelled
	ru.cancel()
	r.notify()
	return nil
}

// Runs returns all known runs, oldest first.
func (r *Runner) Runs() []Run {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Run, 0, len(r.runs))
	for _, ru := range r.runs {
		out = append(out, ru.snapshot())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Shutdown cancels all running actions and waits for them to exit.
func (r *Runner) Shutdown() {
	r.mu.Lock()
	for _, ru := range r.runs {
		if ru.State == Running {
			ru.State = Cancelled
			ru.cancel()
		}
	}
	r.mu.Unlock()
	r.wg.Wait()
}

// prune drops the oldest finished runs. Called with r.mu held.
func (r *Runner) prune() {
	var finished []int64
	for id, ru := range r.runs {
		if ru.State != Running {
			finished = append(finished, id)
		}
	}
	if len(finished) <= maxFinished {
		return
	}
	sort.Slice(finished, func(i, j int) bool { return finished[i] < finished[j] })
	for _, id := range finished[:len(finished)-maxFinished] {
		delete(r.runs, id)
	}
}

// snapshot is called with the runner's mutex held.
func (ru *run) snapshot() Run {
	s := ru.Run
	// The tail may start mid-character, and programs may emit anything.
	s.Output = strings.ToValidUTF8(string(ru.out.buf), "\uFFFD")
	return s
}

// tailBuffer keeps the last maxOutput bytes written to it. It shares the
// runner's mutex.
type tailBuffer struct {
	mu  *sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.writeLocked(p)
	return len(p), nil
}

func (t *tailBuffer) writeLocked(p []byte) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > maxOutput {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-maxOutput:]...)
	}
}
