package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"meat.dev/meat"
)

// endless is an input that never ends; reading all of it would hang.
type endless struct{ read int }

func (e *endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	e.read += len(p)
	return len(p), nil
}

func TestReadBoundedStopsPastLimit(t *testing.T) {
	src := &endless{}
	diff, err := readBounded(src)
	if err != nil {
		t.Fatal(err)
	}
	if want := meat.MaxTotalDiffBytes + 1; len(diff) != want || src.read != want {
		t.Errorf("read %d bytes, returned %d, want %d", src.read, len(diff), want)
	}
	err = checkDiff(diff, "stdin")
	if err == nil || !strings.Contains(err.Error(), "over the 4MB limit") || !strings.Contains(err.Error(), "narrower") {
		t.Errorf("oversize diff: got error %v", err)
	}
}

func TestReadBoundedKeepsDiffAtLimit(t *testing.T) {
	want := strings.Repeat("x", meat.MaxTotalDiffBytes)
	diff, err := readBounded(strings.NewReader(want))
	if err != nil || diff != want {
		t.Fatalf("got %d bytes, error %v", len(diff), err)
	}
	if err := checkDiff(diff, "stdin"); err != nil {
		t.Errorf("diff at the limit: %v", err)
	}
}

func TestCheckDiffBlank(t *testing.T) {
	for _, diff := range []string{"", " \n", strings.Repeat("\n", meat.MaxTotalDiffBytes+1)} {
		if err := checkDiff(diff, "stdin"); err == nil || err.Error() != "no diff to read (stdin)" {
			t.Errorf("%d blank bytes: got error %v", len(diff), err)
		}
	}
}

// fakeGit puts a shell script named git first in PATH.
func fakeGit(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestReadDiffStopsGit: a git that never stops on its own, run by a wrapper
// script, must be cut off at the limit and gone when readDiff returns.
func TestReadDiffStopsGit(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Setenv("PID_FILE", pidFile)
	fakeGit(t, "yes +line &\necho $! >\"$PID_FILE\"\nwait $!\n")
	diff, source, err := readDiff([]string{"HEAD"}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkDiff(diff, source); err == nil {
		t.Errorf("%d byte diff: want an error", len(diff))
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	if _, err := fmt.Sscan(string(data), &pid); err != nil {
		t.Fatal(err)
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.Signal(syscall.Signal(0)); err != os.ErrProcessDone {
		t.Errorf("git's child %d is still there after readDiff returned (%v)", pid, err)
	}
}

// TestReadDiffGitFailure: git's own message must survive, also when git wrote
// some output before it failed.
func TestReadDiffGitFailure(t *testing.T) {
	fakeGit(t, "echo partial\necho 'fatal: broken object' >&2\nexit 128\n")
	_, _, err := readDiff([]string{"HEAD"}, false, false)
	want := `reading "HEAD": git show --format=fuller -m --first-parent HEAD: fatal: broken object`
	if err == nil || err.Error() != want {
		t.Errorf("got %v, want %s", err, want)
	}
}
