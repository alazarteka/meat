package meat

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

// The whole* functions are the tools as they were when they read all of their
// input into memory. The streaming versions must return the same bytes.

func wholeReadFile(tb *toolbox, in readFileInput) (string, bool) {
	abs, err := tb.resolveInRoot(in.Path)
	if err != nil {
		return err.Error(), true
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return fmt.Sprintf("read %s: %v", in.Path, err), true
	}
	text := string(data)
	if in.StartLine > 0 || in.EndLine > 0 {
		text = wholeSliceLines(text, in.StartLine, in.EndLine)
	}
	return wholeTruncate(text), false
}

func wholeSliceLines(text string, start, end int) string {
	lines := strings.Split(text, "\n")
	if start < 1 {
		start = 1
	}
	if end < 1 || end > len(lines) {
		end = len(lines)
	}
	if start > len(lines) {
		return ""
	}
	var b strings.Builder
	for i := start; i <= end; i++ {
		fmt.Fprintf(&b, "%d\t%s\n", i, lines[i-1])
	}
	return b.String()
}

func wholeGrep(tb *toolbox, in grepInput) (string, bool) {
	cmd := exec.Command("git", "grep", "-n", "-I", "--no-color", "-e", in.Pattern)
	cmd.Dir = tb.root
	out, err := cmd.Output()
	if len(out) == 0 {
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
			return "(no matches)", false
		}
		if err != nil {
			return fmt.Sprintf("git grep: %v", err), true
		}
		return "(no matches)", false
	}
	return wholeTruncate(wholeCapLines(string(out), 200)), false
}

func wholeCapLines(s string, max int) string {
	sc := bufio.NewScanner(strings.NewReader(s))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var b strings.Builder
	n := 0
	for sc.Scan() {
		if n >= max {
			fmt.Fprintf(&b, "... (truncated, more than %d lines)\n", max)
			break
		}
		b.WriteString(sc.Text())
		b.WriteByte('\n')
		n++
	}
	return b.String()
}

func wholeTruncate(s string) string {
	if len(s) <= maxToolOutput {
		return s
	}
	cut := maxToolOutput
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n... (truncated, %d total bytes)", len(s))
}

func TestReadFileMatchesWholeFileRead(t *testing.T) {
	root := t.TempDir()
	tb := &toolbox{root: root}
	contents := []string{
		"", "\n", "\n\n", "a", "a\n", "a\nb", "a\r\nb\r\n",
		strings.Repeat("\x80", maxToolOutput+10), // no rune start to cut at
		strings.Repeat("line of text\n", 5000),
		strings.Repeat("line of text\n", 5000) + "no newline",
	}
	for d := -2; d <= 2; d++ {
		contents = append(contents,
			strings.Repeat("x", maxToolOutput+d),
			// A 4-byte rune at every offset across the cut.
			strings.Repeat("x", maxToolOutput+d-2)+"😀 tail",
			strings.Repeat("x", maxToolOutput+d-4)+"😀 tail",
			// Lines that end around sliceLines's 64KB buffer.
			"a\n"+strings.Repeat("y", 64*1024+d)+"\nb\n",
			"a\n"+strings.Repeat("y", 64*1024+d),
			strings.Repeat("y", 3*64*1024+d)+"\nb",
		)
	}
	ranges := [][2]int{{0, 0}, {-1, -1}, {1, 0}, {0, 1}, {1, 1}, {2, 2}, {2, -5}, {-5, 2}, {3, 2}, {2, 4000}, {4990, 9999}, {9999, 0}}
	check := func(in readFileInput) {
		t.Helper()
		raw, _ := json.Marshal(in)
		got, gotErr := tb.readFile(raw)
		want, wantErr := wholeReadFile(tb, in)
		if got != want || gotErr != wantErr {
			t.Errorf("%+v: got %d bytes (error %v), want %d bytes (error %v)", in, len(got), gotErr, len(want), wantErr)
		}
	}
	for i, content := range contents {
		name := fmt.Sprintf("f%d", i)
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, r := range ranges {
			check(readFileInput{Path: name, StartLine: r[0], EndLine: r[1]})
		}
	}

	if err := os.Mkdir(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(os.DevNull, filepath.Join(root, "null")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"dir", "missing", "null"} {
		check(readFileInput{Path: path})
		check(readFileInput{Path: path, StartLine: 1, EndLine: 5})
	}
}

func TestGrepMatchesWholeOutput(t *testing.T) {
	const mb = 1 << 20
	tb := &toolbox{root: gitRepo(t, map[string]string{
		"a.txt": "one\n" +
			strings.Repeat("n199\n", 199) + strings.Repeat("n200\n", 200) + strings.Repeat("n201\n", 201) +
			strings.Repeat("many\n", 5000) +
			strings.Repeat("crlf\r\n", 300) +
			strings.Repeat("rune "+strings.Repeat("é", 50)+"\n", 250) +
			strings.Repeat("wide "+strings.Repeat("w", 20000)+"\n", 250) + // 4MB in the first 200 lines
			"giant " + strings.Repeat("g", mb) + "\n" +
			"mixed\nmixed " + strings.Repeat("g", mb) + "\nmixed\n",
	})}
	for _, pattern := range []string{"one", "n199", "n200", "n201", "many", "crlf", "rune", "wide", "giant", "mixed", "absent", "."} {
		raw, _ := json.Marshal(grepInput{Pattern: pattern})
		got, gotErr := tb.grep(context.Background(), raw)
		want, wantErr := wholeGrep(tb, grepInput{Pattern: pattern})
		if got != want || gotErr != wantErr {
			t.Errorf("%q: got %d bytes (error %v), want %d bytes (error %v)", pattern, len(got), gotErr, len(want), wantErr)
		}
	}

	// Outside a repo git fails with no output.
	tb.root = t.TempDir()
	raw, _ := json.Marshal(grepInput{Pattern: "x"})
	got, gotErr := tb.grep(context.Background(), raw)
	want, wantErr := wholeGrep(tb, grepInput{Pattern: "x"})
	if !gotErr || got != want || gotErr != wantErr {
		t.Errorf("outside a repo: got %q (error %v), want %q (error %v)", got, gotErr, want, wantErr)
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

// TestGrepStopsGit: git may be a wrapper script whose child does the work.
// Once grep has its lines, neither may be left running. This git never stops
// on its own, so a grep that reads all of its output hangs.
func TestGrepStopsGit(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Setenv("PID_FILE", pidFile)
	fakeGit(t, "yes a.go:1:match &\necho $! >\"$PID_FILE\"\nwait $!\n")
	tb := &toolbox{root: t.TempDir()}
	out, isErr := tb.grep(context.Background(), json.RawMessage(`{"pattern":"match"}`))
	want := strings.Repeat("a.go:1:match\n", 200) + "... (truncated, more than 200 lines)\n"
	if isErr || out != want {
		t.Errorf("got %d bytes (error %v), want %d", len(out), isErr, len(want))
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
		t.Errorf("git's child %d is still there after grep returned (%v)", pid, err)
	}
}

func TestGrepCancel(t *testing.T) {
	fakeGit(t, "exec sleep 60\n")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	tb := &toolbox{root: t.TempDir()}
	if out, isErr := tb.grep(ctx, json.RawMessage(`{"pattern":"x"}`)); !isErr {
		t.Errorf("canceled grep: want an error, got %q", out)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("canceled grep returned after %s", d)
	}
}
