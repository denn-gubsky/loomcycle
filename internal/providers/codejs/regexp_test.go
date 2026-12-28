package codejs

import (
	"math/rand/v2"
	"os"
	"regexp/syntax"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

// goja compiles a regular expression literal when the body is created, and Go's
// regexp writes counted repeats out: a short source could take all memory.
func TestCompileBody_RefusesHugeRegularExpressions(t *testing.T) {
	fill := func(unit string) string { return "x=[" + strings.Repeat(unit+",", (MaxSource-10)/(len(unit)+1)) + "]" }
	thousand := "(?:" + strings.Repeat("a", 1000) + "){1000}"
	bodies := map[string]string{
		"counted repeats":        fill("/(?:" + strings.Repeat("a", 100) + "){1000}/"),
		"twenty literals":        "x=[" + strings.Repeat("/"+thousand+"/,", 20) + "]",
		"nested repeats":         fill("/(?:(?:" + strings.Repeat("a", 30) + "){30}){33}/"),
		"open repeats":           fill("/(?:" + strings.Repeat(`\w`, 100) + "){999,}/"),
		"optional repeats":       fill("/(?:" + strings.Repeat(`[a-z]`, 100) + "){0,1000}/i"),
		"in a function":          "function run() {} function u() { return [" + strings.Repeat("/"+thousand+"/,", 200) + "] }",
		"case of wide ranges":    fill("/[b-\uffee]/i"),
		"case in one class":      "x=/[" + strings.Repeat(`b-\uffee`, 30_000) + "]/i",
		"case of escaped ranges": fill(`/[b-\u{1fffe}]/iu`),
	}
	if name := os.Getenv(crashCaseEnv); name != "" {
		debug.SetMemoryLimit(1 << 30)
		hangGuard()
		if _, err := CompileBody("index.js", bodies[name]); err == nil || !strings.Contains(err.Error(), "regular expressions are too large") {
			t.Errorf("err = %v, want the regular expressions refused", err)
		}
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		if m.TotalAlloc > 1<<30 {
			t.Errorf("compiling allocated %d MiB", m.TotalAlloc>>20)
		}
		return
	}
	for name, src := range bodies {
		if len(src) > MaxSource {
			t.Fatalf("%s is %d bytes, over the size a body may have", name, len(src))
		}
		if out, err := runCrashCase(t, name); err != nil {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
}

func TestRegexpSize_CountsWhatIsWrittenOut(t *testing.T) {
	for _, tc := range []struct {
		pattern, flags string
		least, most    int
	}{
		{"abc", "", 3, 3},
		{"a{1000}", "", 1000, 1010},
		{"(?:a{10}b){20,}", "", 21 * 11, 21*20 + 10},
		{"((a{10}){10}){10}", "", 1000, 2000},
		{"[a{1000}]", "", 1, 1},
		{`a\{1000}`, "", 7, 7},
		{`\u{1000}`, "u", 1, 1},
		{`\u{1000}`, "", 1000, 1010}, // without the flag, a thousand u's
		{"[]a{100}]", "", 100, 110},
		{"a{,1000}", "", 8, 8},
		{"a{5000}", "", 1000, 1010}, // by the engine that does not write it out
		{"[a-z]", "i", 1, 16},
		{`[\u0000-\uffff]`, "i", 4000, 5000},
		{`[\u0000-\uffff]`, "", 1, 1},
		{strings.Repeat("(?:", 10) + "a" + strings.Repeat("){1000}", 10), "", maxRegexpSize, maxRegexpSize * 2},
	} {
		if n := regexpSize(tc.pattern, tc.flags); n < tc.least || n > tc.most {
			t.Errorf("regexpSize(%q, %q) = %d, want %d to %d", tc.pattern, tc.flags, n, tc.least, tc.most)
		}
	}
}

// Whatever the pattern, the estimate must keep up with what Go makes of it.
func TestRegexpSize_IsNoLessThanGoMakesOfIt(t *testing.T) {
	tokens := []string{"a", "b", "a", ".", "[a-c]", "[^]a{9}]", `[\]{9}]`, `\w`, `\{`, "|", "*", "+", "?", "^", "$", "(", "(?:", ")", ")", "{", "}", "{2}", "{3,}", "{2,5}", "{0,7}", "{,9}", "{1}", ","}
	rng := rand.New(rand.NewPCG(1, 2))
	compiled := 0
	for range 200_000 {
		var b strings.Builder
		for range 1 + rng.IntN(12) {
			b.WriteString(tokens[rng.IntN(len(tokens))])
		}
		pattern := b.String()
		if strings.Contains(pattern, "[^]") { // JavaScript's any character, which goja rewrites
			pattern = strings.ReplaceAll(pattern, "[^]", "[^a]")
		}
		re, err := syntax.Parse(pattern, syntax.Perl)
		if err != nil {
			continue
		}
		prog, err := syntax.Compile(re.Simplify())
		if err != nil {
			t.Fatal(err)
		}
		compiled++
		if n := regexpSize(pattern, ""); len(prog.Inst) > 2*n+3 {
			t.Fatalf("%q compiles to %d instructions; regexpSize gives %d", pattern, len(prog.Inst), n)
		}
	}
	if compiled < 1000 {
		t.Errorf("only %d patterns compiled", compiled)
	}
}
