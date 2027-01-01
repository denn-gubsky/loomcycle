package http

import (
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/redact"
)

func TestThinkingMask_ASecretSplitOverDeltasIsMasked(t *testing.T) {
	pem := "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("QUJDREVGR0hJSktMTU5PUA==\n", 3) + "-----END PRIVATE KEY-----"
	const static, dynamic = "alpha-part-one\nbravo-part-two\n\ncharlie-part-three", "delta-first-line\necho-second-line"
	for name, tc := range map[string]struct{ text, secret string }{
		"a known value of several lines":      {"it is\n" + static + "\nso there", "part"},
		"a registered value of several lines": {"it is\n" + dynamic + "\nso there", "-line"},
		"only the start of such a value":      {"it is\nalpha-part-one\nand Authorization: Bearer abcdefghijkl", "abcdefghijkl"},
		"a known value":                       {"first line\nthe token is " + emitSecret + ", so use it\nlast", emitSecret},
		"a header":                            {"call it with Authorization: Bearer abcdefghijkl\nthen read", "abcdefghijkl"},
		"a value on the next line":            {"the file says\npassword:\n  hunter2hunter2\nwhich is odd", "hunter2hunter2"},
		"a private key":                       {"it holds\n" + pem + "\nwhich I must not print", "QUJDREVGR0hJSktMTU5PUA=="},
	} {
		t.Run(name, func(t *testing.T) {
			r := redact.New(map[string]string{"LOOMCYCLE_GITEA_TOKEN": emitSecret, "LOOMCYCLE_MULTI_SECRET": static}, true)
			r.RegisterCredential(redact.Holder{}, dynamic)
			for _, size := range []int{1, 3, 7, len(tc.text)} {
				m := thinkingMask{r: r}
				var got strings.Builder
				for i := 0; i < len(tc.text); i += size {
					got.WriteString(m.add(tc.text[i:min(i+size, len(tc.text))]))
				}
				got.WriteString(m.flush())
				if strings.Contains(got.String(), tc.secret) {
					t.Errorf("deltas of %d: stored %q", size, got.String())
				}
				if want := r.String(tc.text); got.String() != want {
					t.Errorf("deltas of %d: stored %q, want it masked as a whole is: %q", size, got.String(), want)
				}
				if !m.takeChanged() || m.takeChanged() {
					t.Errorf("deltas of %d: the change was not reported exactly once", size)
				}
			}
		})
	}
}

// A viewer that follows the stored events sees thinking line by line, not only
// once it is over.
func TestThinkingMask_ACompleteLineDoesNotWaitForTheEnd(t *testing.T) {
	m := thinkingMask{r: redact.New(nil, true)}
	if got := m.add("one\ntwo"); got != "one\n" {
		t.Errorf("stored %q, want the complete line", got)
	}
	if got := m.add(" more\n\nthree"); got != "two more\n\n" {
		t.Errorf("stored %q, want the next complete lines", got)
	}
	if got := m.flush(); got != "three" || m.takeChanged() {
		t.Errorf("the rest = %q, want it unmasked", got)
	}
}
