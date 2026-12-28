package embed

import (
	"strings"
	"testing"
)

func TestEscapeAround_LeavesOnlyAPlainEmbedAsWritten(t *testing.T) {
	esc := strings.NewReplacer(`[`, `\[`, `]`, `\]`, `_`, `\_`, `*`, `\*`).Replace
	for in, want := range map[string]string{
		"![[/kb/notes]]":                   "![[/kb/notes]]",
		"a_b ![[/kb/my_doc]] [c] ![[T 2]]": `a\_b ![[/kb/my_doc]] \[c\] ![[T 2]]`,
		"[[/kb/link]]":                     `\[\[/kb/link\]\]`,
		"![[/kb/_draft_]]":                 `!\[\[/kb/\_draft\_\]\]`,
		"![[a*b*]]":                        `!\[\[a\*b\*\]\]`,
		// Left as written it would read as an image.
		"![[x]](https://e.com/i.png)": `!\[\[x\]\](https://e.com/i.png)`,
		"![[]] [x]":                   `!\[\[\]\] \[x\]`,
	} {
		if got := EscapeAround(in, esc); got != want {
			t.Errorf("EscapeAround(%q) = %q, want %q", in, got, want)
		}
	}
}
