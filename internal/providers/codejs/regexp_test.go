package codejs

import (
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/dop251/goja"
)

// distinct is a class of n characters no two of which make a range.
func distinct(n, from int) string {
	var b strings.Builder
	for i := range n {
		b.WriteRune(rune(from + 2*i))
	}
	return "[" + b.String() + "]"
}

// alternatives is n branches that each start with a class of their own.
func alternatives(n, size int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = distinct(size, 0x3400+2*i*size) + "a"
	}
	return "(?:" + strings.Join(parts, "|") + ")"
}

// goja compiles a regular expression literal when the body is created, and Go's
// regexp writes counted repeats out: a short source could take all memory. A
// body is refused, or compiled within the bound.
func TestCompileBody_BoundsRegularExpressions(t *testing.T) {
	// The others may be refused or not; only the memory counts.
	const refused, either = true, false
	fill := func(literal string) string {
		return "x=[" + strings.Repeat(literal+",", (MaxSource-10)/(len(literal)+1)) + "]"
	}
	one := func(before, unit, after string) string {
		return "x=" + before + strings.Repeat(unit, (MaxSource-len(before)-len(after)-2)/len(unit)) + after
	}
	a := func(n int) string { return strings.Repeat("a", n) }
	bodies := map[string]struct {
		src     string
		refused bool
	}{
		"counted repeats":        {fill("/(?:" + a(100) + "){1000}/"), refused},
		"twenty literals":        {"x=[" + strings.Repeat("/(?:"+a(1000)+"){1000}/,", 20) + "]", refused},
		"nested repeats":         {fill("/(?:(?:" + a(30) + "){30}){33}/"), refused},
		"open repeats":           {fill("/(?:" + strings.Repeat(`\w`, 100) + "){999,}/"), refused},
		"optional repeats":       {fill("/(?:" + strings.Repeat("[a-z]", 100) + "){0,1000}/i"), refused},
		"in a function":          {"function run() {} function u() { return [" + strings.Repeat("/(?:"+a(1000)+"){1000}/,", 200) + "] }", refused},
		"a large class repeated": {fill("/^" + distinct(300, 0x3400) + "{990}$/"), refused},
		"large classes branch":   {fill("/^" + alternatives(200, 50) + "$/"), refused},
		"optional classes":       {fill("/^" + strings.Repeat(distinct(50, 0x3400)+"?a", 100) + "$/"), either},
		"captures":               {fill("/^" + strings.Repeat("(", 400) + distinct(500, 0x3400) + strings.Repeat(")", 400) + "$/"), refused},
		"many ways through":      {fill("/^" + distinct(20, 0x3400) + `{2,400}\b{400}(?:` + distinct(200, 0x4000) + "|b)$/"), refused},
		"optional characters":    {fill("/^(?:a?){999}$/"), refused},
		"case of wide ranges":    {fill("/[b-\uffee]/i"), refused},
		"case in one class":      {one("/[", `b-\uffee`, "]/i"), refused},
		"case after a name":      {one("/[[:word:]", "b-\uffee", "]/i"), refused},
		"case after a backslash": {one("/[", "b-\\\uffee", "]/i"), refused}, // goja drops the backslash
		"case of unicode ranges": {fill(`/[b-\u{1fffe}]/iu`), refused},
		"case of two halves":     {fill(`/[b-\ud83f\udffe]/iu`), refused},
		"letters":                {one("/", "a", "/"), either},
		"letters, any case":      {one("/", "a", "/i"), either},
		"any characters":         {one("/", ".", "/"), either},
		"spaces":                 {one("/", `\s`, "/"), either},
		"stars":                  {one("/", "a*", "/"), either},
		"branches":               {one("/", "ab|c|", "/"), either},
		"tiny literals":          {fill("/^a$/"), either},
		"lookaheads":             {fill("/(?=a)[ab]{3}cdefghijk/"), either},
		"lookahead and spaces":   {one("/(?=a)", `\s`, "/"), either},
		"lookahead and repeats":  {one("/(?=a)", "(?:a{999}){999}", "/"), either},
		"repeats over 1000":      {one("/a{1001}", `\w{999}`, "/"), either},
	}
	if name := os.Getenv(crashCaseEnv); name != "" {
		hangGuard()
		var before, after runtime.MemStats
		debug.SetMemoryLimit(1 << 30)
		runtime.ReadMemStats(&before)
		_, err := CompileBody("index.js", bodies[name].src)
		runtime.ReadMemStats(&after)
		// Parsing the largest source takes some 100 MiB, spread over its time.
		if spent := after.TotalAlloc - before.TotalAlloc; spent > maxRegexpBytes+128<<20 {
			t.Errorf("creating the body allocated %d MiB, want at most %d", spent>>20, maxRegexpBytes>>20+128)
		}
		if err == nil && bodies[name].refused {
			t.Error("the body was not refused")
		}
		if err != nil && !strings.Contains(err.Error(), "regular expressions are too large") {
			t.Error(err)
		}
		return
	}
	for name, tc := range bodies {
		if len(tc.src) > MaxSource {
			t.Fatalf("%s is %d bytes, over the size a body may have", name, len(tc.src))
		}
		if out, err := runCrashCase(t, name); err != nil {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
}

// The estimate is held to what goja and Go really allocate for a pattern. It
// may be too high; too low is what would let a body through.
func TestRegexpCost_IsNoLessThanGojaAllocates(t *testing.T) {
	type literal struct{ pattern, flags string }
	r := strings.Repeat
	literals := []literal{
		{r("a", 1000), ""}, {r("a", 1000), "i"}, {r("k", 900), "i"}, {"^" + r("k", 900) + "$", "i"}, {r(`\w`, 1000), "i"}, {r(`\s`, 1000), ""}, {r(`\S`, 1000), "i"}, {r(".", 1000), ""}, {r("[^]", 1000), "s"},
		{"(?:" + r("a", 100) + "){1000}", ""}, {"(?:" + r("a", 100) + "){0,1000}", ""}, {"((a{10}){10}){10}", ""}, {"(?:(?:ab?){0,30}){2,33}", "i"}, {"(?:a|b*|c+){1000}", ""}, {"(?:){1000}", ""}, {"(?:()){1000}", ""}, {"(a?){1000}", ""}, {r("a{2}", 1000), ""},
		// A class in a repeat, one of the cases that a scan of the text missed.
		{"^" + distinct(300, 0x3400) + "{990}$", ""}, {"^" + distinct(3000, 0x3400) + "{900,}$", ""}, {distinct(3000, 0x3400) + "{990}", ""}, {"^" + distinct(300, 0x100) + "{400,990}$", "i"},
		{"[b-\\\uffee]", "i"}, {"[[:word:]b-\uffee]{100}", "i"}, {"^[[:word:]b-\uffee]{100}$", "i"},
		{"^" + alternatives(200, 50) + "$", ""}, {"^" + alternatives(300, 5) + "$", "i"}, {alternatives(300, 5), ""}, {"^(?:" + r(distinct(100, 0x3400)+"?a", 100) + ")$", ""}, {"^" + r("(", 400) + distinct(500, 0x3400) + r(")", 400) + "$", ""},
		{"^" + r(`\b`, 900) + distinct(500, 0x3400) + "$", ""}, {"^" + r("(?:", 300) + distinct(500, 0x3400) + r(")*b", 300) + "$", ""},
		// Every place a character leads to goes through the same steps again.
		{"^" + distinct(20, 0x3400) + `{2,25}\b{99}(?:` + distinct(200, 0x4000) + "|b)$", ""}, {"^(?:ab?){300}" + r("()", 100) + distinct(50, 0x3400) + "$", ""},
		{r("abc|abd|", 300), ""}, {`[\u4e00-\u9fff\u0400-\u04ff]{1,1000}`, "i"}, {`[\ud83d\ude00-\ud83d\ude4f]{900}`, "u"}, {"[\U0001f600-\U0001f64f]{900}", ""}, {"\\\U0001f600{900}", ""},
		// By the other engine.
		{"(?=a)" + r("a", 1000), ""}, {"(?=a)" + r(`\s`, 1000), "i"}, {"(?=a)" + r("[a-z]", 1000), "i"}, {"(?=a)" + r("(a)", 1000), ""}, {"(?=a)(?:" + r("a", 1000) + "){1000}", ""}, {"a{1001}(?:" + r("a", 1000) + "){1000}", ""}, {"(a)" + r(`\1`, 1000), ""}, {"(?=a)" + distinct(3000, 0x3400) + "{990}", "i"}, {"(?=a)" + r("ab|c|", 1000), ""}, {"(?=)" + r("[b-\uffee]", 1000), "i"},
	}
	parts := []string{"a", "k", "ab", ".", `\w`, `\s`, "[a-c]", "[^a]", distinct(20, 0x3400), distinct(200, 0x4000), "|", "*", "+?", "?", "(", "(?:", ")", ")", "{2}", "{9,}", "{2,25}", "{0,7}", "{99}", `\b`, "(?=a)"}
	rng := rand.New(rand.NewPCG(3, 4))
	for range 20_000 {
		var b strings.Builder
		for range 1 + rng.IntN(14) {
			b.WriteString(parts[rng.IntN(len(parts))])
		}
		pattern := b.String()
		if rng.IntN(2) == 0 {
			pattern = "^(?:" + pattern + ")$"
		}
		literals = append(literals, literal{pattern, []string{"", "i", "s", "m"}[rng.IntN(4)]})
	}
	if os.Getenv(crashCaseEnv) == "" {
		if out, err := runCrashCase(t, "all"); err != nil {
			t.Errorf("%v\n%s", err, out)
		}
		return
	}
	debug.SetMemoryLimit(2 << 30)
	compiled, worst := 0, 0.0
	for _, l := range literals {
		var cost regexpCost
		_ = cost.add(l.pattern, l.flags)
		if cost.bytes > maxRegexpBytes {
			continue // refused
		}
		src := "x=/" + l.pattern + "/" + l.flags
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := goja.Compile("x", src, false)
		runtime.ReadMemStats(&after)
		if err != nil {
			continue
		}
		compiled++
		real := float64(after.TotalAlloc-before.TotalAlloc) - 25_000 // the rest of the body
		if share := real / cost.bytes; share > worst {
			worst = share
			fmt.Printf("%.2f of the estimate %.0f for %.60q %s\n", share, cost.bytes, l.pattern, l.flags)
		}
		if real > cost.bytes {
			t.Errorf("%.90q %s took %.0f bytes; the estimate is %.0f", l.pattern, l.flags, real, cost.bytes)
		}
	}
	if compiled < 3000 {
		t.Errorf("only %d patterns compiled", compiled)
	}
}
