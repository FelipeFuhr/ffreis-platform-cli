package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// safeJoin resolves rel beneath root and refuses anything that escapes it.
//
// Every path tfctl reads is derived from a generated `.tfproject.yaml`, so traversal is
// not a live threat today — but "it is generated, therefore trusted" is exactly the
// assumption that stops holding the moment someone hand-edits a descriptor or a future
// command takes a path from a flag. Constraining the input is cheaper than auditing that
// assumption forever, and it makes the scanner's variable-path findings genuinely
// resolved rather than suppressed.
func safeJoin(root, rel string) (string, error) {
	if !filepath.IsAbs(root) {
		abs, err := filepath.Abs(root)
		if err != nil {
			return "", fmt.Errorf("resolving project root %q: %w", root, err)
		}
		root = abs
	}
	joined := filepath.Clean(filepath.Join(root, rel))
	within, err := filepath.Rel(root, joined)
	if err != nil {
		return "", fmt.Errorf("resolving %q under %q: %w", rel, root, err)
	}
	if within == ".." || strings.HasPrefix(within, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes the project root", rel)
	}
	return joined, nil
}

// readUnder reads a file that must live beneath root. A path that escapes, or a file that
// is absent, both read as "" — callers treat an unreadable optional file as not-present.
func readUnder(root, rel string) string {
	p, err := safeJoin(root, rel)
	if err != nil {
		return ""
	}
	// #nosec G304 -- p was just resolved by safeJoin, which rejects anything outside
	// root. This is the single read path for every optional file tfctl inspects, so the
	// check is adjacent to the use rather than trusted from a caller.
	raw, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return string(raw)
}
