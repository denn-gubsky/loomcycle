package embed

import (
	"strings"
	"testing"
)

func esc(s string) string {
	return strings.NewReplacer(`[`, `\[`, `]`, `\]`, `|`, `\|`).Replace(s)
}

func TestScan_TellsAnEmbedFromTextThatShowsOne(t *testing.T) {
	src := "![[/a]] `![[/code]]` !\\[\\[/b\\]\\] \\![[/c]] **![[/d_e_]]**\n\n```\n![[/fence]]\n```\n\n| h |\n| --- |\n| ![[/cell]] |\n"
	var got []string
	for _, o := range scan(src).occs {
		if o.real {
			got = append(got, "embed "+o.text)
			if !strings.HasPrefix(src[o.start:], o.text) {
				t.Errorf("%s is not at %d", o.text, o.start)
			}
		} else {
			got = append(got, "text "+o.text)
		}
	}
	want := "embed ![[/a]], text ![[/b]], text ![[/c]], embed ![[/d_e_]], embed ![[/cell]]"
	if s := strings.Join(got, ", "); s != want {
		t.Errorf("scan = %s, want %s", s, want)
	}
}

func TestEscape_WritesEachEmbedAsText(t *testing.T) {
	const src = "![[/a]] `![[/a]]`\n\n| h |\n| --- |\n| ![[/a]] |"
	const want = "!\\[\\[/a\\]\\] `![[/a]]`\n\n| h |\n| --- |\n| !\\[\\[/a\\]\\] |"
	if got := Escape(src, esc); got != want {
		t.Errorf("Escape = %q, want %q", got, want)
	}
}

func TestRestore_KeepsAnEmbedThatWouldBreakItsTableAsText(t *testing.T) {
	const body = "!\\[\\[/a\\]\\]\n\n| h |\n| --- |\n| !\\[\\[/a\\|b\\]\\] |"
	const want = "![[/a]]\n\n| h |\n| --- |\n| !\\[\\[/a\\|b\\]\\] |"
	if got := Restore(body, "![[/a]] ![[/a|b]]", esc); got != want {
		t.Errorf("Restore = %q, want %q", got, want)
	}
}
