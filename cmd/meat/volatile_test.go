package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"meat.dev/meat"
)

const (
	shaA = "1111111111111111111111111111111111111111"
	shaB = "2222222222222222222222222222222222222222"
)

func showText(sha, date, blobs, body string) string {
	return "commit " + sha + "\nAuthor:     a <a@x>\nAuthorDate: " + date + "\nCommit:     a <a@x>\nCommitDate: " + date +
		"\n\n    " + body + "\n\n" + filePatch("f", blobs)
}

func filePatch(name, blobs string) string {
	return "diff --git a/" + name + " b/" + name + "\nindex " + blobs + " 100644\n--- a/" + name + "\n+++ b/" + name + "\n@@ -1 +1 @@\n-old\n+new\n"
}

func binaryPatch(blobs string) string {
	return "diff --git a/b.bin b/b.bin\nindex " + blobs + " 100644\nBinary files a/b.bin and b/b.bin differ\n"
}

func TestMaskVolatile(t *testing.T) {
	base := showText(shaA, "Mon", "aaaaaaa..bbbbbbb", "msg")
	merge := func(sha, parents string) string {
		return strings.Replace(showText(sha, "Mon", "aaaaaaa..bbbbbbb", "msg"), "\nAuthor: ", "\nMerge: "+parents+"\nAuthor: ", 1)
	}
	for _, tc := range []struct {
		name string
		a, b string
		same bool
	}{
		{"new ids and dates", base, showText(shaB, "Tue", "ccccccc..ddddddd", "msg"), true},
		{"longer abbreviation", base, showText(shaA, "Mon", "aaaaaaa0..bbbbbbb0", "msg"), true},
		{"decorated commit line", base, strings.Replace(base, shaA, shaB+" (HEAD -> main)", 1), true},
		{"merge parents", merge(shaA, "aaaaaaa bbbbbbb"), merge(shaB, "ccccccc ddddddd"), true},
		{"plain git diff", filePatch("f", "aaaaaaa..bbbbbbb"), filePatch("f", "ccccccc..ddddddd"), true},
		{"git show default format",
			"commit " + shaA + "\nAuthor: a <a@x>\nDate:   Mon\n\n    msg\n",
			"commit " + shaB + "\nAuthor: a <a@x>\nDate:   Tue\n\n    msg\n", true},
		{"after extended headers",
			"diff --git a/f b/g\nold mode 100644\nnew mode 100755\nsimilarity index 90%\nrename from f\nrename to g\nindex aaaaaaa..bbbbbbb\n--- a/f\n+++ b/g\n",
			"diff --git a/f b/g\nold mode 100644\nnew mode 100755\nsimilarity index 90%\nrename from f\nrename to g\nindex ccccccc..ddddddd\n--- a/f\n+++ b/g\n", true},

		{"merge versus plain commit", base, merge(shaA, "aaaaaaa bbbbbbb"), false},
		{"file mode", base, strings.Replace(base, " 100644", " 100755", 1), false},
		{"author", base, strings.Replace(base, "Author:     a", "Author:     b", 1), false},
		{"message", base, showText(shaA, "Mon", "aaaaaaa..bbbbbbb", "msg2"), false},
		{"commit id in message", showText(shaA, "Mon", "a..b", "commit "+shaA), showText(shaA, "Mon", "a..b", "commit "+shaB), false},
		{"index line in message", showText(shaA, "Mon", "a..b", "index abc..def"), showText(shaA, "Mon", "a..b", "index abc..fff"), false},
		{"index line in hunk", base + " index abc..def\n", base + " index abc..fff\n", false},
		{"unindented text outside headers", "Subject: x\n\nindex abc..def\n--- \n", "Subject: x\n\nindex abc..fff\n--- \n", false},
		{"unindented commit line outside a header", "commit " + shaA + "\nwas bad\n", "commit " + shaB + "\nwas bad\n", false},
		{"binary content", binaryPatch("aaaaaaa..bbbbbbb"), binaryPatch("aaaaaaa..ccccccc"), false},
		{"masked text is not a literal", "diff --git a/f b/f\nindex ~\n--- a/f\n", "diff --git a/f b/f\nindex aaa..bbb\n--- a/f\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, la := maskVolatile(tc.a)
			b, lb := maskVolatile(tc.b)
			if (a == b) != tc.same {
				t.Errorf("masked equal = %v, want %v:\n%q\n%q", a == b, tc.same, a, b)
			}
			if tc.same && len(la) != len(lb) {
				t.Errorf("equal masks but %d and %d volatile lines", len(la), len(lb))
			}
		})
	}
}

// restoreThroughCache stores smart as the result for oldDiff and loads it back
// for newDiff.
func restoreThroughCache(t *testing.T, oldDiff, newDiff, smart, summary string) (string, bool) {
	t.Helper()
	dir := t.TempDir()
	m, vol := maskVolatile(oldDiff)
	cacheStore(dir, cacheKey(m, "m", "r"), &meat.Result{SmartDiff: smart, Summary: summary}, vol...)
	m, vol = maskVolatile(newDiff)
	res, ok := cacheLoad(dir, cacheKey(m, "m", "r"), vol...)
	if !ok {
		return "", false
	}
	return res.SmartDiff, true
}

func TestRestoreVolatile(t *testing.T) {
	const ab, cd, ef = "aaaaaaa..bbbbbbb", "ccccccc..ddddddd", "eeeeeee..fffffff"
	two := func(x, y string) string { return filePatch("f", x) + filePatch("g", y) }

	// Two files share an index line and still do: either source is right.
	if got, ok := restoreThroughCache(t, two(ab, ab), two(cd, cd), filePatch("g", ab), ""); !ok || got != filePatch("g", cd) {
		t.Errorf("shared index line: ok=%v\n%s", ok, got)
	}
	// They have since diverged: which one a retained line came from is unknown.
	if got, ok := restoreThroughCache(t, two(ab, ab), two(cd, ef), filePatch("g", ab), ""); ok {
		t.Errorf("ambiguous index line should miss, got:\n%s", got)
	}
	// An identical re-run stays a hit.
	if got, ok := restoreThroughCache(t, two(ab, ab), two(ab, ab), two(ab, ab), ""); !ok || got != two(ab, ab) {
		t.Errorf("identical re-run: ok=%v\n%s", ok, got)
	}
	// A swap must be simultaneous, not one replacement after another.
	if got, ok := restoreThroughCache(t, two(ab, cd), two(cd, ab), two(ab, cd), ""); !ok || got != two(cd, ab) {
		t.Errorf("swapped index lines: ok=%v\n%s", ok, got)
	}
	// A binary file's kept line reads the same as a text file's blanked one.
	if got, ok := restoreThroughCache(t, filePatch("f", ab)+binaryPatch(ab), filePatch("f", cd)+binaryPatch(ab), binaryPatch(ab), ""); ok {
		t.Errorf("binary/text collision should miss, got:\n%s", got)
	}
	// Elided index lines need no restoring; the others still map correctly, and
	// hunk rows that quote an index line are never touched.
	quote := "+index " + ab + " 100644\n"
	if got, ok := restoreThroughCache(t, two(ab, cd)+quote, two(cd, ef)+quote, filePatch("g", cd)+quote, ""); !ok || got != filePatch("g", ef)+quote {
		t.Errorf("partial result: ok=%v\n%s", ok, got)
	}
	// A summary that quotes a stale id can't be restored.
	old, now := showText(shaA, "Mon", ab, "m"), showText(shaB, "Mon", ab, "m")
	if _, ok := restoreThroughCache(t, old, now, old, "Reverts "+shaA[:8]); ok {
		t.Error("summary quoting a stale commit id should miss")
	}
	if _, ok := restoreThroughCache(t, old, old, old, "Reverts "+shaA[:8]); !ok {
		t.Error("identical re-run should hit whatever the summary says")
	}
}

// TestCacheOldEntries covers entries written before volatile lines were stored:
// a plain Result, under the hash of the unmasked diff.
func TestCacheOldEntries(t *testing.T) {
	dir := t.TempDir()
	write := func(diff string) {
		t.Helper()
		data, err := json.Marshal(meat.Result{SmartDiff: diff, Summary: "old"})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, cacheKey(diff, "m", "r")+".json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for diff, wantHit := range map[string]bool{
		showText(shaA, "Mon", "a..b", "m"):        false, // the key changed
		binaryPatch("a..b"):                       false, // same key, nothing recorded
		"--- a/f\n+++ b/f\n@@ -1 +1 @@\n-a\n+b\n": true,  // nothing volatile
	} {
		write(diff)
		masked, vol := maskVolatile(diff)
		res, ok := cacheLoad(dir, cacheKey(masked, "m", "r"), vol...)
		if ok != wantHit || ok && res.SmartDiff != diff {
			t.Errorf("hit = %v, want %v for %q", ok, wantHit, diff)
		}
	}
}

// structuralModel submits a plan that depends only on the diff's structure, so
// equal changes get equal plans whatever ids surround them. Dropping the first
// file leaves only the second one's index line to restore.
type structuralModel struct{ dropFirstFile bool }

func (m structuralModel) Generate(_ context.Context, _ string, msgs []meat.Message, _ []meat.Tool) (*meat.Response, error) {
	remove := ""
	if m.dropFirstFile {
		_, numbered, _ := strings.Cut(msgs[0].Content[0].Text, "```diff\n")
		var starts []int
		for i, l := range strings.Split(numbered, "\n") {
			if strings.Contains(l, "|diff --git ") {
				starts = append(starts, i+1)
			}
		}
		remove = fmt.Sprintf(`{"start_line":%d,"end_line":%d}`, starts[0], starts[1]-1)
	}
	return &meat.Response{Content: []meat.Block{{
		Type: "tool_use", ID: "1", ToolName: "submit",
		ToolInput: json.RawMessage(`{"remove":[` + remove + `],"replace":[],"fold":[],"summary":"s"}`),
	}}}, nil
}

// TestRunCacheSurvivesRebase rebases a real commit and checks both when the
// cache hits and that every hit prints exactly what a recompute would.
func TestRunCacheSurvivesRebase(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not found: %v", err)
	}
	t.Chdir(t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	clock := 1700000000
	gitRun := func(args ...string) {
		t.Helper()
		clock += 60 // every commit gets its own date, and so its own id
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
			fmt.Sprintf("GIT_AUTHOR_DATE=%d +0000", clock), fmt.Sprintf("GIT_COMMITTER_DATE=%d +0000", clock))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	var lines []string
	for i := range 100 {
		lines = append(lines, fmt.Sprintf("row %d", i))
	}
	write := func(name string, edit map[int]string) {
		t.Helper()
		out := append([]string(nil), lines...)
		for i, s := range edit {
			out[i] = s
		}
		if err := os.WriteFile(name, []byte(strings.Join(out, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitRun("init", "-q", "-b", "main")
	write("a.txt", nil)
	write("b.txt", nil)
	gitRun("add", "-A")
	gitRun("commit", "-q", "-m", "base")
	gitRun("checkout", "-q", "-b", "feature")
	write("a.txt", map[int]string{50: "changed"})
	write("b.txt", map[int]string{50: "changed too"})
	gitRun("commit", "-q", "-am", "feature\n\ncommit "+shaA+"\nindex abc1234..def5678")

	for _, model := range []structuralModel{{dropFirstFile: false}, {dropFirstFile: true}} {
		dir := t.TempDir()
		check := func(name, rev string, wantHit bool) {
			t.Helper()
			diff, err := gitShow(rev)
			if err != nil {
				t.Fatal(err)
			}
			print := func(noCache bool, dir string) (string, bool) {
				var out, stderr bytes.Buffer
				err := run(context.Background(), runOpts{
					diff: diff, model: "m", rubric: "r", cacheDir: dir, noCache: noCache,
					compute: func(ctx context.Context) (*meat.Result, error) {
						return meat.Abridge(ctx, model, meat.Request{UnifiedDiff: diff})
					},
					render: func(res *meat.Result) { renderJSON(&out, res, meat.ElisionLine(diff, res.SmartDiff)) },
					stderr: &stderr,
				})
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				return out.String(), strings.Contains(stderr.String(), "meat: cached")
			}
			got, hit := print(false, dir)
			if hit != wantHit {
				t.Errorf("%s: cache hit = %v, want %v", name, hit, wantHit)
			}
			if want, _ := print(true, ""); got != want {
				t.Errorf("%s: cached output differs from a recompute:\n got %s\nwant %s", name, got, want)
			}
		}
		rebaseOnto := func(branch, file string, edit map[int]string) {
			t.Helper()
			gitRun("checkout", "-q", "-B", branch+"-base", "main")
			write(file, edit)
			gitRun("add", "-A")
			gitRun("commit", "-q", "-m", "upstream")
			gitRun("checkout", "-q", "-B", branch, "feature")
			gitRun("rebase", "-q", branch+"-base")
		}

		check("first run", "feature", false)
		check("identical re-run", "feature", true)
		rebaseOnto("other-file", "c.txt", nil)
		check("rebased over another file", "other-file", true)
		rebaseOnto("below", "b.txt", map[int]string{90: "upstream"})
		check("rebased over an edit below the hunk", "below", true)
		gitRun("commit", "-q", "--amend", "--no-edit", "--reset-author")
		check("amended without changes", "below", true)
		gitRun("commit", "-q", "--amend", "-m", "reworded")
		check("reworded", "below", false)
		rebaseOnto("above", "b.txt", map[int]string{0: "upstream\nrows"})
		check("rebased over added lines above", "above", false)
	}
}
