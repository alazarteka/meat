package meat

import (
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// The rescan* functions are the direct definitions of what diffLayout and
// referenceIndex precompute: walk back to the hunk or file start every time.

func rescanTriple(lines []sourceLine, layout diffLayout, line int, side byte) pythonTripleState {
	start := line
	for start > 0 && layout.kinds[start] != diffLineHunkHeader {
		start--
	}
	var state pythonTripleState
	for i := start; i < line; i++ {
		if pythonLineOnSide(lines, layout, i, side) {
			scanPythonTripleLine(lines[i].text[1:], &state)
		}
	}
	return state
}

func rescanHunkEnd(layout diffLayout, line int) int {
	for i := line + 1; i < len(layout.kinds); i++ {
		switch layout.kinds[i] {
		case diffLineHunkHeader, diffLineHeader, diffLineOldFile, diffLineMailSignature:
			return i
		}
	}
	return len(layout.kinds)
}

func rescanHiddenReferences(lines []sourceLine, layout diffLayout, state planState) error {
	insideTriple, depthBefore := pythonNewSideStates(lines, layout)
	var problems []error
	for i, line := range lines {
		if !state.hidden[i] || !layout.python[i] || !isHunkSource(layout.kinds[i]) || len(line.text) < 2 || line.text[0] == '-' || insideTriple[i] || depthBefore[i] != 0 {
			continue
		}
		name, ok := simpleAssignedReference(pythonCodeWithoutStrings(line.text[1:]))
		if !ok {
			continue
		}
		for j := range lines {
			if layout.fileID[j] != layout.fileID[i] || state.hidden[j] || !isHunkSource(layout.kinds[j]) || len(lines[j].text) < 2 || insideTriple[j] {
				continue
			}
			if line.text[0] == '+' && lines[j].text[0] == '-' {
				continue
			}
			if !containsIdentifier(pythonCodeWithoutStrings(lines[j].text[1:]), name) {
				continue
			}
			if foldIndex := state.folded[i]; foldIndex >= 0 {
				problems = append(problems, fmt.Errorf("fold[%d]: hides definition %q on line %d while retained line %d still references it; keep the definition and fold only its interior", foldIndex, name, i+1, j+1))
			} else {
				problems = append(problems, fmt.Errorf("remove: hides definition %q on line %d while retained line %d still references it; keep the definition and compress only its interior", name, i+1, j+1))
			}
			break
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return joinEditPlanErrors(problems)
}

// trickyPythonDiffs are hand-picked layouts plus random hunks drawn from rows
// that open, close, or fake triple quotes and share identifiers.
func trickyPythonDiffs() []string {
	diffs := []string{
		"",
		"not a diff\n",
		// Quote opened on one side only, then a second hunk that must start clean.
		"diff --git a/a.py b/a.py\n--- a/a.py\n+++ b/a.py\n@@ -1,4 +1,4 @@\n-x = \"\"\"\n+x = 1\n y = x\n-\"\"\"\n+z = '''\n w = y\n@@ -20,2 +20,2 @@\n a = 1\n-b = a\n+b = 2\n",
		// No git header; adjacent raw files; a mail trailer.
		"--- a/a.py\n+++ b/a.py\n@@ -0,0 +1,2 @@\n+x = '''\n+y = 1\n--- a/b.py\n+++ b/b.py\n@@ -0,0 +1,1 @@\n+z = x\n-- \n2.40.0\n",
		// Missing hunk header, countless header, and a file with no body.
		"diff --git a/a.py b/a.py\n--- a/a.py\n+++ b/a.py\n+x = '''\n+y = x\n",
		"diff --git a/a.py b/a.py\n--- a/a.py\n+++ b/a.py\n@@\n+x = '''\n+y = x\n+'''\n",
		"diff --git a/a.py b/b.py\nrename from a.py\nrename to b.py\n",
		// No-newline markers between sides, one git section holding two languages.
		"diff --git a/a.py b/a.py\n--- a/a.py\n+++ b/a.py\n@@ -1 +1,2 @@\n-x = \"\"\"a\n\\ No newline at end of file\n+x = '''\n+y = 1\n\\ No newline at end of file\n--- a/b.js\n+++ b/b.js\n@@ -0,0 +1 @@\n+use(x)\n",
	}
	bodies := []string{
		`"""`, `'''`, `x = """`, `end"""`, `s = "'''"`, `# """`, `t = '\'' + """a""" + '''`, `"""doc"""`, "",
		"x = 1", "x.y = 2", "self.x = x", "ax = x1", "use(x)", "use(x.y)", "call(self.x.y)", `print("x")`, "é = xé", "éx = 3",
		"y: int = x", "z = (", ")", "def f(x):", "    x = y", "    return x.y", "import os", "@dec", "if x: \\",
	}
	rng := rand.New(rand.NewSource(1))
	for n := 0; n < 150; n++ {
		var b strings.Builder
		for file := 0; file < 1+rng.Intn(3); file++ {
			name := fmt.Sprintf("f%d.%s", file, []string{"py", "py", "py", "go"}[rng.Intn(4)])
			if rng.Intn(4) > 0 {
				fmt.Fprintf(&b, "diff --git a/%s b/%s\n", name, name)
			}
			fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", name, name)
			for hunk := 0; hunk < 1+rng.Intn(3); hunk++ {
				var rows strings.Builder
				oldCount, newCount := 0, 0
				for row := 0; row < 1+rng.Intn(25); row++ {
					marker := " -+"[rng.Intn(3)]
					if marker != '+' {
						oldCount++
					}
					if marker != '-' {
						newCount++
					}
					rows.WriteByte(marker)
					rows.WriteString(bodies[rng.Intn(len(bodies))] + "\n")
					if rng.Intn(20) == 0 {
						rows.WriteString("\\ No newline at end of file\n")
					}
				}
				fmt.Fprintf(&b, "@@ -1,%d +1,%d @@\n%s", oldCount, newCount, rows.String())
			}
		}
		diffs = append(diffs, b.String())
	}
	for _, d := range diffs[:len(diffs):len(diffs)] {
		diffs = append(diffs, strings.ReplaceAll(d, "\n", "\r\n"), strings.TrimSuffix(d, "\n"))
	}
	return diffs
}

func TestLayoutIndexMatchesRescan(t *testing.T) {
	inString := 0
	for n, raw := range trickyPythonDiffs() {
		lines := splitSourceLines(raw)
		layout := analyzeDiff(lines)
		for i := range lines {
			if got, want := layout.hunkEnd[i], rescanHunkEnd(layout, i); got != want {
				t.Fatalf("diff %d line %d: hunkEnd = %d, want %d\n%s", n, i+1, got, want, raw)
			}
			if !layout.python[i] || !isHunkSource(layout.kinds[i]) {
				continue
			}
			for side, got := range map[byte]pythonTripleState{'-': layout.oldTriple[i], '+': layout.newTriple[i]} {
				want := rescanTriple(lines, layout, i, side)
				if got != want {
					t.Fatalf("diff %d line %d side %c: triple state = %d, want %d\n%s", n, i+1, side, got, want, raw)
				}
				if want != pythonTripleNone {
					inString++
				}
			}
		}
	}
	if inString < 100 {
		t.Fatalf("only %d rows were inside a string; the inputs no longer exercise the index", inString)
	}
}

func TestHiddenReferencesMatchRescan(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	rejected := 0
	for n, raw := range trickyPythonDiffs() {
		lines := splitSourceLines(raw)
		layout := analyzeDiff(lines)
		for density := 1; density <= 4; density++ {
			state := newPlanState(len(lines))
			for i := range lines {
				state.hidden[i] = rng.Intn(5) < density
				if state.hidden[i] && rng.Intn(3) == 0 {
					state.folded[i] = rng.Intn(4)
				}
			}
			got, want := validateHiddenReferences(lines, layout, state), rescanHiddenReferences(lines, layout, state)
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("diff %d hidden %v:\n got %v\nwant %v\n%s", n, state.hidden, got, want, raw)
			}
			if want != nil {
				rejected++
			}
		}
	}
	if rejected < 100 {
		t.Fatalf("only %d plans were rejected; the inputs no longer exercise the index", rejected)
	}
}

// TestHiddenReferencesAllocateLinearly guards against rescanning the file for
// every hidden definition. Each scanned row builds a string, so allocations
// count the rows visited without depending on the machine's speed.
func TestHiddenReferencesAllocateLinearly(t *testing.T) {
	allocs := func(rows int) float64 {
		var b strings.Builder
		fmt.Fprintf(&b, "diff --git a/a.py b/a.py\n--- a/a.py\n+++ b/a.py\n@@ -0,0 +1,%d @@\n", 2*rows)
		for i := 0; i < rows; i++ {
			fmt.Fprintf(&b, "+self.v%d = 1\n+call(%d)\n", i, i)
		}
		lines := splitSourceLines(b.String())
		layout := analyzeDiff(lines)
		state := newPlanState(len(lines))
		for i := 4; i < len(lines); i += 2 {
			state.hidden[i] = true
		}
		var err error
		n := testing.AllocsPerRun(1, func() { err = errors.Join(err, validateHiddenReferences(lines, layout, state)) })
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	small, large := allocs(200), allocs(800)
	if large > 8*small { // 4x the input: linear is about 4x, a rescan about 16x
		t.Fatalf("allocations grew from %.0f to %.0f for 4x the input; want linear growth", small, large)
	}
	t.Logf("allocations: %.0f, then %.0f for 4x the input", small, large)
}
