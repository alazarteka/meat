package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"

	"meat.dev/meat"
)

// cacheDir is the directory holding cached results. Overridable via MEAT_CACHE
// (set it to empty to disable caching) and tests.
func cacheDir() string {
	if v, ok := os.LookupEnv("MEAT_CACHE"); ok {
		return v // may be "" to disable
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".meat")
}

// cacheKey is the content hash that names a cached result. It covers every
// input that shapes the answer: the diff text, the model id, and the complete
// rubric/compiler protocol (via its hash) — so editing the diff, switching
// models, or upgrading either model guidance or a hard compiler invariant
// misses the cache and recomputes, while an identical re-run hits.
//
// run passes the diff through maskVolatile first, so a rebase or amend that
// leaves the change identical hits too. The surrounding tree, which the agent
// may consult through read_file/grep, has never been part of the key; a rebase
// makes it likelier that the tree has moved, so a hit can reflect judgement
// formed against an older one. -no-cache recomputes.
func cacheKey(diff, model, rubric string) string {
	h := sha256.New()
	// NUL separators keep field boundaries unambiguous: a NUL can't appear in
	// a model id or rubric hash and is vanishingly unlikely to matter for diffs.
	h.Write([]byte(rubric))
	h.Write([]byte{0})
	h.Write([]byte(model))
	h.Write([]byte{0})
	h.Write([]byte(diff))
	return hex.EncodeToString(h.Sum(nil))
}

// cacheEntry is the stored form: the Result's own fields plus the volatile
// lines (see maskVolatile) of the diff it was computed from.
type cacheEntry struct {
	meat.Result
	Volatile []string `json:"volatile,omitempty"`
}

// cacheLoad returns a cached result for the key, and whether one was found. A
// missing or unreadable/corrupt entry is treated as a miss (caching is a
// best-effort optimization, never a hard dependency). volatile holds the current
// diff's volatile lines, which replace the stored ones in the result; an entry
// where that can't be done safely is a miss too.
func cacheLoad(dir, key string, volatile ...string) (*meat.Result, bool) {
	if dir == "" {
		return nil, false
	}
	data, err := os.ReadFile(filepath.Join(dir, key+".json"))
	if err != nil {
		return nil, false
	}
	var e cacheEntry
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, false
	}
	smart, ok := restoreVolatile(e.SmartDiff, e.Summary, e.Volatile, volatile)
	if !ok {
		return nil, false
	}
	e.SmartDiff = smart
	return &e.Result, true
}

// cacheStore writes a result for the key, along with the volatile lines of the
// diff it came from. Failures are silently ignored: a
// machine that can't write the cache should still print its answer.
func cacheStore(dir, key string, res *meat.Result, volatile ...string) {
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	data, err := json.Marshal(cacheEntry{Result: *res, Volatile: volatile})
	if err != nil {
		return
	}
	// Write atomically so a concurrent reader never sees a half-written file.
	tmp, err := os.CreateTemp(dir, key+".*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return
	}
	if err := os.Rename(tmpName, filepath.Join(dir, key+".json")); err != nil {
		os.Remove(tmpName)
	}
}
