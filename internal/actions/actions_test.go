package actions

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func script(t *testing.T, dir, name, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), mode); err != nil {
		t.Fatal(err)
	}
}

func wait(t *testing.T, r *Runner, id int64) Run {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, run := range r.Runs() {
			if run.ID == id && run.State != Running {
				return run
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("run %d did not finish", id)
	return Run{}
}

func newRunner(t *testing.T) (*Runner, string) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := NewRunner(dir, []string{"PATH=/usr/bin:/bin", "TREECLE_SOCKET=/sock"}, func(doc, id string) (string, error) {
		return "context for " + id + " in " + filepath.Base(doc), nil
	})
	t.Cleanup(r.Shutdown)
	return r, dir
}

func TestActions(t *testing.T) {
	r, dir := newRunner(t)
	script(t, dir, "b", "", 0o755)
	script(t, dir, "a", "", 0o755)
	script(t, dir, "not-executable", "", 0o644)
	script(t, dir, ".hidden", "", 0o755)
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := r.Actions()
	if err != nil || !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("Actions() = %v, %v", got, err)
	}
	if _, err := r.Start("not-executable", filepath.Join(dir, "doc.md"), "n1", nil); err == nil {
		t.Error("started a non-executable")
	}
	if _, err := r.Start("../b", filepath.Join(dir, "doc.md"), "n1", nil); err == nil {
		t.Error("started a path outside the directory")
	}

	missing := NewRunner(filepath.Join(dir, "nope"), nil, nil)
	if got, err := missing.Actions(); err != nil || len(got) != 0 {
		t.Errorf("missing dir: %v, %v", got, err)
	}
}

func TestRunSucceeds(t *testing.T) {
	r, dir := newRunner(t)
	script(t, dir, "echo", `cat; echo; echo "$TREECLE_NODE_ID $TREECLE_ACTION $TREECLE_SOCKET"; echo "$TREECLE_DOCUMENT"; pwd; echo oops >&2`, 0o755)
	started, err := r.Start("echo", filepath.Join(dir, "doc.md"), "n1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if started.State != Running || started.NodeID != "n1" || started.Document != filepath.Join(dir, "doc.md") {
		t.Errorf("started = %+v", started)
	}
	run := wait(t, r, started.ID)
	if run.State != Succeeded {
		t.Errorf("state = %v, output %q", run.State, run.Output)
	}
	if want := "context for n1 in doc.md\nn1 echo /sock\n" + dir + "/doc.md\n" + dir + "\noops\n"; run.Output != want {
		t.Errorf("output = %q, want %q", run.Output, want)
	}
}

func TestRunFails(t *testing.T) {
	r, dir := newRunner(t)
	script(t, dir, "fail", "echo bad; exit 3", 0o755)
	started, err := r.Start("fail", filepath.Join(dir, "doc.md"), "n1", nil)
	if err != nil {
		t.Fatal(err)
	}
	run := wait(t, r, started.ID)
	if run.State != Failed || !strings.Contains(run.Output, "bad") || !strings.Contains(run.Output, "exit status 3") {
		t.Errorf("run = %+v", run)
	}
}

func TestCancelKillsChildren(t *testing.T) {
	r, dir := newRunner(t)
	marker := filepath.Join(dir, "marker")
	// The child sleeps then writes a marker; cancelling must stop it too.
	script(t, dir, "slow", "(sleep 1; touch "+marker+") & wait", 0o755)
	started, err := r.Start("slow", filepath.Join(dir, "doc.md"), "n1", nil)
	if err != nil {
		t.Fatal(err)
	}
	ch, unsub := r.Subscribe()
	defer unsub()
	if err := r.Cancel(started.ID); err != nil {
		t.Fatal(err)
	}
	<-ch
	run := wait(t, r, started.ID)
	if run.State != Cancelled {
		t.Errorf("state = %v", run.State)
	}
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Error("child process survived cancellation")
	}
	if err := r.Cancel(started.ID); err == nil {
		t.Error("cancelled a finished run")
	}
}

func TestOutputTail(t *testing.T) {
	r, dir := newRunner(t)
	// More than maxOutput bytes, ending with a multi-byte character.
	script(t, dir, "loud", `i=0; while [ $i -lt 3000 ]; do printf 'ééééééé\n'; i=$((i+1)); done; printf END`, 0o755)
	started, err := r.Start("loud", filepath.Join(dir, "doc.md"), "n1", nil)
	if err != nil {
		t.Fatal(err)
	}
	run := wait(t, r, started.ID)
	if len(run.Output) > maxOutput+8 || !strings.HasSuffix(run.Output, "END") {
		t.Errorf("output length %d, suffix %q", len(run.Output), run.Output[len(run.Output)-10:])
	}
	if !strings.ContainsRune(run.Output, 'é') || strings.ToValidUTF8(run.Output, "") != run.Output {
		t.Error("output is not valid UTF-8")
	}
}

func TestDoneCalled(t *testing.T) {
	r, dir := newRunner(t)
	script(t, dir, "ok", "", 0o755)
	done := make(chan struct{})
	if _, err := r.Start("ok", filepath.Join(dir, "doc.md"), "n1", func() { close(done) }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("done not called")
	}
	called := false
	if _, err := r.Start("missing", filepath.Join(dir, "doc.md"), "n1", func() { called = true }); err == nil || !called {
		t.Errorf("failed start: err %v, done called %v", err, called)
	}
}

func TestBaseEnv(t *testing.T) {
	env, err := BaseEnv()
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(env, "\n")
	for _, want := range []string{"HOME=/", "USER=", "PATH=", "/bin:"} {
		if !strings.Contains(joined, want) {
			t.Errorf("BaseEnv lacks %q:\n%s", want, joined)
		}
	}
}
