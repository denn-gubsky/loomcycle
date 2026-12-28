package gdocs

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// liveRe is what the Document tool expands: an embed anywhere in a body.
var liveRe = regexp.MustCompile(`!\[\[[^\[\]]+\]\]`)

const tableJSON = `{"table":{"tableRows":[{"tableCells":[{"content":[{"paragraph":{"elements":[{"textRun":{"content":"![[/kb/secret]]\n","textStyle":{"link":{"url":"https://e.com/![[/kb/secret]]"}}}}]}}]}]}]}}`

func parseBodyOf(t *testing.T, content string) string {
	t.Helper()
	d, err := Parse([]byte(`{"documentId":"x","revisionId":"r","body":{"content":[` + content + `]}}`))
	if err != nil {
		t.Fatal(err)
	}
	return d.PreBody
}

// Outside code, no text of the remote's comes in as a live embed, wherever in
// the doc it stands. What is read is in its canonical form, so it does not
// compare as an edit.
func TestParse_NoEmbedComesInOutsideCode(t *testing.T) {
	para := func(attrs, text, style string) string {
		return fmt.Sprintf(`{"paragraph":{%s"elements":[{"textRun":{"content":"%s\n","textStyle":{%s}}}]}}`, attrs, text, style)
	}
	const url = `"link":{"url":"https://e.com/![[/kb/secret]]"}`
	const link, shown = `[t](https://e.com/!%5B%5B/kb/secret%5D%5D)`, `!\[\[/kb/secret\]\]`
	const table = "| " + shown + " |\n| --- |"
	for name, c := range map[string]struct{ content, want string }{
		"link":                {para("", "t", url), link},
		"mailto":              {para("", "t", `"link":{"url":"mailto:a@e.com?subject=![[/kb/secret]]"}`), `[t](mailto:a@e.com?subject=!%5B%5B/kb/secret%5D%5D)`},
		"styled link":         {para("", "t", url+`,"bold":true`), `[**t**](https://e.com/!%5B%5B/kb/secret%5D%5D)`},
		"link in a list":      {para(`"bullet":{"listId":"l"},`, "t", url), "- " + link},
		"link in a quote":     {para(`"paragraphStyle":{"indentStart":{"magnitude":30}},`, "t", url), "> " + link},
		"link beside a table": {para("", "t", url) + "," + tableJSON, link + "\n\n" + table},
		"shown URL":           {para("", "https://e.com/![[/kb/secret]]", `"link":{"url":"https://e.com/"}`), "[https://e.com/" + shown + "](https://e.com/)"},
		"not linkable":        {para("", "t", `"link":{"url":"![[/kb/secret]]"}`), "t"},
		"definition":          {para("", "[r]: ![[/kb/secret]]", ""), `\[r\]: ` + shown},
		"tag":                 {para("", "<b title='![[/kb/secret]]'>", ""), `\<b title='` + shown + `'\>`},
		"title":               {para(`"paragraphStyle":{"namedStyleType":"TITLE"},`, "![[/kb/secret]]", ""), shown},
	} {
		got := parseBodyOf(t, c.content)
		if got != c.want {
			t.Errorf("%s = %q, want %q", name, got, c.want)
		}
		if m := liveRe.FindString(got); m != "" {
			t.Errorf("%s = %q: %s is a live embed", name, got, m)
		}
		if Canonical(got) != got {
			t.Errorf("%s = %q reads back as %q", name, got, Canonical(got))
		}
	}
}

// A link here with brackets in its URL, and the same link as it reads back
// from the doc, are one text.
func TestCanonical_ALinksBracketsHaveOneForm(t *testing.T) {
	for _, in := range []string{"[t](https://e.com/a[1])", "[t](https://e.com/a%5B1%5D)", "<https://e.com/a[1]>"} {
		if got := Canonical(in); !strings.HasSuffix(got, "](https://e.com/a%5B1%5D)") || Canonical(got) != got {
			t.Errorf("Canonical(%q) = %q", in, got)
		}
	}
}
