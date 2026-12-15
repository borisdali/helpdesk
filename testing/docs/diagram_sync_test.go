// Package docs_test guards the documentation against drifting from itself.
//
// A diagram that appears on two pages (the postmortem loop is on POSTMORTEM.md and on the maturity
// page) is two things to keep right, and the second is forgotten the first time the first changes.
// This fails when they differ.
package docs_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mermaidBlocks returns the contents of the ```mermaid blocks of a markdown file, in order.
func mermaidBlocks(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var blocks []string
	var cur []string
	in := false
	for _, line := range strings.Split(string(raw), "\n") {
		switch {
		case !in && strings.TrimSpace(line) == "```mermaid":
			in, cur = true, nil
		case in && strings.TrimSpace(line) == "```":
			in = false
			blocks = append(blocks, strings.Join(cur, "\n"))
		case in:
			cur = append(cur, line)
		}
	}
	if in {
		t.Fatalf("%s: a ```mermaid block is never closed", path)
	}
	return blocks
}

func TestThePostmortemLoopDiagramIsTheSameOnEveryPageThatShowsIt(t *testing.T) {
	docs := filepath.Join("..", "..", "docs")
	main := mermaidBlocks(t, filepath.Join(docs, "POSTMORTEM.md"))
	if len(main) != 1 || !strings.Contains(main[0], "vault postmortem") {
		t.Fatalf("POSTMORTEM.md has %d mermaid block(s), want its one loop diagram", len(main))
	}
	for _, page := range []string{"CUSTOMER_MATURITY_MODEL.md"} {
		var loop string
		for _, b := range mermaidBlocks(t, filepath.Join(docs, page)) {
			if strings.Contains(b, "vault postmortem") {
				loop = b
			}
		}
		if loop == "" {
			t.Errorf("%s shows no postmortem loop diagram: it is meant to carry the same one as POSTMORTEM.md", page)
			continue
		}
		if loop != main[0] {
			t.Errorf("%s has a different postmortem loop diagram from POSTMORTEM.md: change both, or neither", page)
		}
	}
}
