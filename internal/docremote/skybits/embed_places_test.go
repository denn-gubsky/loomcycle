package skybits

import (
	"regexp"
	"testing"
)

// liveRe is what the Document tool expands: an embed anywhere in a body.
var liveRe = regexp.MustCompile(`!\[\[[^\[\]]+\]\]`)

// Outside code, no text of the remote's comes in as a live embed, wherever in
// the HTML it stands. What is read is in its canonical form, so it does not
// compare as an edit.
func TestToMarkdown_NoEmbedComesInOutsideCode(t *testing.T) {
	for in, want := range map[string]string{
		`<p><a href="https://e.com/![[/kb/secret]]">t</a></p>`:                     `[t](https://e.com/!%5B%5B/kb/secret%5D%5D)`,
		`<p><a href="![[/kb/secret]]">t</a></p>`:                                   `[t](!%5B%5B/kb/secret%5D%5D)`,
		`<p><a href="![[/kb/my secret]]">t</a></p>`:                                `[t](!%5B%5B/kb/my%20secret%5D%5D)`,
		`<p><a href="mailto:a@e.com?subject=![[/kb/secret]]">t</a></p>`:            `[t](mailto:a@e.com?subject=!%5B%5B/kb/secret%5D%5D)`,
		`<img src="https://e.com/![[/kb/secret]]" alt="![[/kb/secret]]">`:          `![!\[\[/kb/secret\]\]](https://e.com/!%5B%5B/kb/secret%5D%5D)`,
		`<img src="asset:![[/kb/secret]]" alt="![[/kb/secret]]">`:                  `!\[\[/kb/secret\]\]`,
		`<pre><code class="language-![[/kb/secret]]">x</code></pre>`:               "```\nx\n```",
		`<pre><code lang="![[/kb/secret]]">x</code></pre>`:                         "```\nx\n```",
		`<p><a href="https://e.com" title="![[/kb/secret]]">https://e.com</a></p>`: `[https://e.com](https://e.com)`,
		`<h3 id="![[/kb/secret]]">![[/kb/secret]]</h3>`:                            `**!\[\[/kb/secret\]\]**`,
		`<p>[r]: ![[/kb/secret]]</p>`:                                              `\[r\]: !\[\[/kb/secret\]\]`,
		`<p>&lt;b title="![[/kb/secret]]"&gt;</p>`:                                 `\<b title="!\[\[/kb/secret\]\]">`,
		`<p>&lt;https://e.com/![[/kb/secret]]&gt;</p>`:                             `\<https://e.com/!\[\[/kb/secret\]\]>`,
		`<table><tr><th align="![[/kb/secret]]">![[/kb/secret]]</th></tr></table>`: "| !\\[\\[/kb/secret\\]\\] |\n| --- |",
		// A link in a link's text, which only a table lets HTML hold.
		`<table><tr><td>!<a href="https://a.com"><table><tr><td><a href="https://b.com">x]</a></td></tr></table></a></td></tr></table>`: "| ![x\\]](https://a.com) |\n| --- |",
	} {
		got, err := ToMarkdown(in)
		if err != nil || got != want {
			t.Errorf("ToMarkdown(%q) = %q %v, want %q", in, got, err, want)
		}
		if m := liveRe.FindString(got); m != "" {
			t.Errorf("ToMarkdown(%q) = %q: %s is a live embed", in, got, m)
		}
		if Canonical(got) != got {
			t.Errorf("ToMarkdown(%q) = %q reads back as %q", in, got, Canonical(got))
		}
	}
}

// A URL reads as Canonical writes it, so a link does not compare as an edit.
func TestToMarkdown_ALinksURLIsInItsCanonicalForm(t *testing.T) {
	for in, want := range map[string]string{
		`<p><a href="https://e.com/a[1] (b)/é\x">t</a></p>`:        `[t](<https://e.com/a%5B1%5D%20(b)/%C3%A9%5Cx>)`,
		`<p><a href="https://e.com/%5B1%5D?a=1&amp;b=2">t</a></p>`: `[t](https://e.com/%5B1%5D?a=1&b=2)`,
	} {
		got, err := ToMarkdown(in)
		if err != nil || got != want || Canonical(got) != got {
			t.Errorf("ToMarkdown(%q) = %q %v (canonical %q), want %q", in, got, err, Canonical(got), want)
		}
	}
}
