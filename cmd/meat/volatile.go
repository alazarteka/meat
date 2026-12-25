package main

import (
	"regexp"
	"strings"
)

// volatilePrefixes start the lines whose values name git objects or times
// rather than the change: a rebase or amend rewrites them while every reviewed
// line stays the same.
var volatilePrefixes = []string{"commit ", "Merge: ", "Date: ", "AuthorDate: ", "CommitDate: ", "index "}

var (
	commitLineRE = regexp.MustCompile(`^commit ([0-9a-f]{40}|[0-9a-f]{64})( \(.*\))?$`)
	indexLineRE  = regexp.MustCompile(`^index [0-9a-f]+\.\.[0-9a-f]+( [0-7]{6})?$`)
)

// maskVolatile blanks the volatile values in diff, so that a rebased or amended
// commit whose change is identical yields the same text. A value is blanked
// only where git itself wrote it:
//
//   - in the header block that opens `git show` output, up to its blank line;
//   - on the index line of a `diff --git` header that a text patch follows. A
//     binary file's index line stays, since it alone identifies the content.
//
// Hunk rows and git show's message rows are indented or carry a marker, so they
// can match neither. The index line's mode is part of the change and stays.
//
// lines lists EVERY line that starts with a volatile prefix, blanked or not.
// restoreVolatile relies on that to notice a kept line that reads the same as
// a blanked one.
func maskVolatile(diff string) (masked string, lines []string) {
	var b strings.Builder
	b.Grow(len(diff))
	copied := 0 // diff[:copied] is already in b
	preamble, fileHeader := false, false
	for pos := 0; pos < len(diff); {
		end, next := len(diff), len(diff)
		if i := strings.IndexByte(diff[pos:], '\n'); i >= 0 {
			end, next = pos+i, pos+i+1
		}
		line, rest := diff[pos:end], diff[next:]

		if pos == 0 && commitLineRE.MatchString(line) {
			preamble = strings.HasPrefix(rest, "Author: ") || strings.HasPrefix(rest, "Merge: ")
		} else if line == "" {
			preamble = false
		}
		if prefix := volatilePrefix(line); prefix != "" {
			lines = append(lines, line)
			suffix, mask := "", preamble
			if prefix == "index " {
				m := indexLineRE.FindStringSubmatch(line)
				mask = fileHeader && m != nil && strings.HasPrefix(rest, "--- ")
				if mask {
					suffix = m[1]
				}
			}
			if mask {
				b.WriteString(diff[copied:pos])
				b.WriteString(prefix)
				b.WriteByte(0) // never appears in git's own header values
				b.WriteString(suffix)
				copied = end
			}
		}
		fileHeader = strings.HasPrefix(line, "diff --git ") || fileHeader && isExtendedHeader(line)
		pos = next
	}
	b.WriteString(diff[copied:])
	return b.String(), lines
}

func volatilePrefix(line string) string {
	for _, p := range volatilePrefixes {
		if strings.HasPrefix(line, p) {
			return p
		}
	}
	return ""
}

// isExtendedHeader reports whether line can sit between a `diff --git` line and
// that file's index line.
func isExtendedHeader(line string) bool {
	for _, p := range diffMetaPrefixes {
		if p != "diff " && p != "index " && strings.HasPrefix(line, p) {
			return true
		}
	}
	return false
}

var hexRunRE = regexp.MustCompile(`[0-9a-f]{7,}`)

// restoreVolatile rewrites a cached reading diff made from a diff whose
// volatile lines were old so that it shows now, the current diff's. Both lists
// come from diffs with equal masked text, so they correspond by position.
//
// Outside hunks a reading diff holds only whole source lines, so replacing by
// text is exact as long as each old text has one current text. When it has
// two (say, identical files that upstream has since made different), the
// source of a retained line is unknown and ok is false.
func restoreVolatile(smart, summary string, old, now []string) (restored string, ok bool) {
	if len(old) != len(now) {
		return "", false
	}
	current := make(map[string]string, len(old))
	changed := false
	summaryHashes := hexRunRE.FindAllString(summary, -1)
	for i, o := range old {
		if v, seen := current[o]; seen && v != now[i] {
			return "", false
		}
		current[o] = now[i]
		if o == now[i] {
			continue
		}
		changed = true
		// The summary is the model's prose. If it quotes a hash that is now
		// out of date, there is no safe rewrite.
		for _, h := range summaryHashes {
			if strings.Contains(o, h) {
				return "", false
			}
		}
	}
	if !changed {
		return smart, true
	}
	rows := strings.Split(smart, "\n")
	for i, row := range rows {
		if v, found := current[row]; found {
			rows[i] = v
		}
	}
	return strings.Join(rows, "\n"), true
}
