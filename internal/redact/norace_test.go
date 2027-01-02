//go:build !race

// Not under the race detector: each is one goroutine working through a large
// input, which costs five to fifteen times as much there. CI runs them plain
// (scripts/ci/race-excluded-tests.sh).

package redact

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestRedactor_ToolInputLargeAndDeepDocuments(t *testing.T) {
	r := New(nil, true)
	// encoding/json refuses to decode past 10000 levels, so the walk never
	// recurses further; such a document is returned as it came, as before.
	for _, depth := range []int{9_000, 20_000} {
		for _, pair := range [][2]string{{`[`, `]`}, {`{"token":`, `}`}} {
			in := strings.Repeat(pair[0], depth) + `"v1"` + strings.Repeat(pair[1], depth)
			got := string(r.ToolInput([]byte(in)))
			want := in
			if depth < 10_000 && pair[0] != "[" {
				want = strings.Replace(in, `"v1"`, `"[redacted]"`, 1)
			}
			if got != want {
				t.Errorf("depth %d of %s: wrong output", depth, pair[0])
			}
		}
	}
	for name, doc := range bigDocs(2 << 20) {
		in := []byte(doc)
		began := time.Now()
		out := r.ToolInput(in)
		took := time.Since(began)
		if !json.Valid(out) || strings.Contains(string(out), "hunter2") {
			t.Errorf("%s: a wrong document came out", name)
		}
		if took > time.Minute && os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" {
			t.Errorf("%s: 2 MiB took %s", name, took)
		}
	}
}

// The redactor never reveals more than the v1.197.0 one did: over every
// combination of what stands before a secret name, the name, the separator,
// what begins the value and what follows it.
func TestRedactor_NeverMasksLessThanTheOldRules(t *testing.T) {
	const secret = "REALsecret9"
	names := []string{"password", "token", "next-token", "DB_PASSWORD", "Authorization: Bearer", "Authorization: Basic"}
	before := []string{"", `{"a":"`, "?", "`", `5" `, "max_tokens: "}
	separators := []string{"=", ": ", " = ", " := ", "==", " => ", `: "`, `="`, `='`, `": "`, `":`, `\": \"`, ":\n  ", `=\`, "=`", " "}
	starts := []string{"", "$", "${", "${A}", "{", "{{x}}", "<", "$(echo ", "f(", "a.", "&", "&a=", "/", "-", "#", "|", `\$`, `\`, ":", "=", "!", "%", "~",
		"-----BEGIN PRIVATE KEY-----\n", "eyJabcdefgh.abcdefgh.", "sk-abcdefghijklmnopqrs-", "process.env.X||"}
	after := []string{"", " x", `"`, `","n":1}`, "'", "}", ")", "; y", `\n`, "\n", "`", ":", "&b=2", ".x"}
	r := New(nil, true)
	for _, name := range names {
		for _, sep := range separators {
			for _, pre := range before {
				for _, start := range starts {
					for _, end := range after {
						in := pre + name + sep + start + secret + end
						was, got := oldString(in), r.String(in)
						if !keeps(got, was) || strings.Contains(got, secret) && !strings.Contains(was, secret) {
							t.Fatalf("reveals more than before:\n in  %q\n was %q\n got %q", in, was, got)
						}
					}
				}
			}
		}
	}
}

// Text built to make a rule rescan its tail for every match stays linear.
func TestRedactor_HostileTextStaysLinear(t *testing.T) {
	r := New(nil, true)
	for _, unit := range []string{
		"-----BEGIN PRIVATE KEY-----\n" + fakePEMBody + "\n", "-----BEGIN PRIVATE KEY-----", "[redacted] PRIVATE KEY-----", "eyJeyJabcdefgh.",
		"db_password=", `db_password="`, "token_count=", "token_count:\n ", "access_token=&", `"db_password":{`, `"db_password":1`, "token_", "key", "_", ":", " ",
	} {
		s := strings.Repeat(unit, 1<<18/len(unit))
		began := time.Now()
		r.String(s)
		if took := time.Since(began); took > 10*time.Second && os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" {
			t.Errorf("256 KiB of %q took %s", unit, took)
		}
	}
}

// TestRedactor_SignedURLManyMatchesInOneValueStayLinear: matches inside one
// long value (no boundary between them) must not each re-scan the value.
// Judged by how the time grows, not by a wall-clock limit, which -race and a
// loaded machine break: 4x the input costs ~4x when linear, ~16x when each
// match re-scans (the draft that did took 37s on 60000 of these).
func TestRedactor_SignedURLManyMatchesInOneValueStayLinear(t *testing.T) {
	r := New(nil, false).WithSignedURLParams()
	best := func(in string) time.Duration {
		var min time.Duration
		for i := 0; i < 3; i++ {
			start := time.Now()
			_ = r.String(in)
			if d := time.Since(start); i == 0 || d < min {
				min = d
			}
		}
		return min
	}
	for _, unit := range []string{"?code=x", "?token=x"} {
		small, large := best(strings.Repeat(unit, 5000)), best(strings.Repeat(unit, 20000))
		if ratio := float64(large) / float64(small); ratio > 8 {
			t.Errorf("%q: 4x the input took %.1fx the time (%v -> %v)", unit, ratio, small, large)
		}
	}
}
