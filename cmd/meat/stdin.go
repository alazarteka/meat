package main

import (
	"io"
	"os"

	"meat.dev/meat"
)

// stdinIsPiped reports whether stdin has data piped/redirected into it (as
// opposed to a terminal). When false, meat falls back to summarizing HEAD.
func stdinIsPiped() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	// A char device is an interactive terminal; anything else (pipe, regular
	// file, socket) means data was redirected in.
	return fi.Mode()&os.ModeCharDevice == 0
}

// readBounded reads a diff, stopping one byte past the size limit. That extra
// byte is how checkDiff tells an oversize diff from one exactly at the limit;
// the rest would only be buffered to be thrown away.
func readBounded(r io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, meat.MaxTotalDiffBytes+1))
	return string(data), err
}
