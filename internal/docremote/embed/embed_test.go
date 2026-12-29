package embed

import (
	"os"
	"strings"
	"testing"
	"time"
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

// Only text is given back as an embed: not a link's URL, a fence's info line,
// code or raw HTML, whose text is no embed's.
func TestRestore_LeavesWhatIsNotText(t *testing.T) {
	const shown = `!\[\[/a\]\]`
	for name, before := range map[string]string{
		"a link's URL":        "[t](https://e.com/" + shown + ") and ",
		"an image's URL":      "![t](https://e.com/" + shown + ") and ",
		"a link's title":      "[t](https://e.com \"" + shown + "\") and ",
		"an autolink":         "<https://e.com/" + shown + "> and ",
		"a definition":        "[t]: https://e.com/" + shown + "\n\n",
		"a fence's info line": "```" + shown + "\nx\n```\n\n",
		"a code span":         "`" + shown + "` and ",
		"raw HTML":            "<b title='" + shown + "'> and ",
		"an HTML block":       "<div>\n" + shown + "\n</div>\n\n",
	} {
		if got := Restore(before+shown, "![[/a]]", esc); got != before+"![[/a]]" {
			t.Errorf("%s: Restore = %q, want only the text's embed back", name, got)
		}
	}
}

// Where the part holds a target as an embed and as text and one of the two is
// gone, nothing says which: it stays text.
func TestRestore_LeavesATextThatMayBeTheShownOne(t *testing.T) {
	const body = `!\[\[/a\]\] more`
	for _, local := range []string{`![[/a]] !\[\[/a\]\]`, `!\[\[/a\]\] ![[/a]]`} {
		if got := Restore(body, local, esc); got != body {
			t.Errorf("local %q: Restore = %q, want the text as it is", local, got)
		}
	}
}

// Two texts differ when only their code or their raw HTML does.
func TestScan_ReadsCodeAndRawHTML(t *testing.T) {
	for _, form := range []string{"<div>\n%\n</div>", "```\n%\n```", "    %", "`%`"} {
		if scan(strings.Replace(form, "%", "one", 1)).text == scan(strings.Replace(form, "%", "two", 1)).text {
			t.Errorf("scan does not read what %q holds", form)
		}
	}
}

// The remote decides how long body is, so the work grows with its size only.
func TestRestore_IsLinearInTheRemotesText(t *testing.T) {
	body := strings.Repeat("`c` !\\[\\[/a\\]\\] ", 400_000) // 6.8 MB
	local := strings.Repeat("![[/a]] ", 2_000)
	start := time.Now()
	got := Restore(body, local, esc)
	took := time.Since(start)
	if n := strings.Count(got, "![[/a]]"); n != 2_000 {
		t.Errorf("Restore gave back %d embeds, want the 2000 held", n)
	}
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" && took > 30*time.Second {
		t.Errorf("Restore took %s", took)
	}
}

// Embeds a remote puts where each breaks its table do not make Restore read
// the whole text again for each of them.
func TestRestore_ReadsTheTextABoundedNumberOfTimes(t *testing.T) {
	const n = 1_000
	local := strings.Repeat("![[/a|b]] ", n) + "![[/c]]"
	body := `!\[\[/c\]\]` + "\n\n| h |\n| --- |\n" + strings.Repeat(`| !\[\[/a\|b\]\] |`+"\n", n)
	scans := 0
	got := restore(body, local, esc, func(s string) reading {
		if s != local {
			scans++
		}
		return scan(s)
	})
	if scans > 1+maxTries {
		t.Errorf("Restore read the text %d times, want at most %d", scans, 1+maxTries)
	}
	if want := strings.Replace(body, `!\[\[/c\]\]`, "![[/c]]", 1); got != want {
		t.Errorf("Restore gave back %d embeds, want the one outside the table only", strings.Count(got, "![["))
	}
}

// Past the limit an embed that would fit stays text too: nothing is lost, and
// nothing is made an embed that this side does not hold.
func TestRestore_PastTheLimitTheRestStaysText(t *testing.T) {
	const bad, good = 2 * maxTries, 40
	local := strings.Repeat("![[/a|b]] ", bad) + strings.Repeat("![[/c]] ", good)
	body := "| h |\n| --- |\n" + strings.Repeat(`| !\[\[/a\|b\]\] |`+"\n", bad) + "\n" + strings.Repeat(`!\[\[/c\]\] `, good)
	if got := Restore(body, local, esc); got != body {
		t.Errorf("Restore gave back %d embeds past its limit", strings.Count(got, "![["))
	}
}

// Each entity is read once: what one stands for starts no other.
func TestUnescapeText_ReadsAnEntityOnce(t *testing.T) {
	for in, want := range map[string]string{
		`&amp;#91; &#38;amp; &amp;copy;`: `&#91; &amp; &copy;`,
		`&copy; &#33; \&amp; &nosuch;`:   `© ! &amp; &nosuch;`,
	} {
		if got := UnescapeText([]byte(in)); got != want {
			t.Errorf("UnescapeText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLinkDest_IsAURLsOneSpelling(t *testing.T) {
	for in, want := range map[string]string{
		`https://e.com/<a>`:          `https://e.com/%3Ca%3E`,
		`https://e.com/(<a>)`:        `<https://e.com/(%3Ca%3E)>`,
		`http://[::1]/![[/a]]`:       `http://[::1]/!%5B%5B/a%5D%5D`,
		`http://![[/a]]/`:            `http://!%5B%5B/a%5D%5D/`,
		`![[::1]]`:                   `!%5B%5B::1%5D%5D`,
		`https://e.com/&#91;&b\`:     `https://e.com/&amp;#91;&b%5C`,
		`https://e.com/?u=//[::1]/x`: `https://e.com/?u=//%5B::1%5D/x`,
	} {
		if got := LinkDest(in); got != want {
			t.Errorf("LinkDest(%q) = %q, want %q", in, got, want)
		}
	}
}
