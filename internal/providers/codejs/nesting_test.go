package codejs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/file"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// crashCaseEnv names the case a re-executed test binary runs. A stack overflow
// ends the process, so the parent, which only reads the child's exit, is what
// can report one.
const crashCaseEnv = "LOOMCYCLE_CODEJS_CRASH_CASE"

// nested is n times open, a 1, and n times close.
func nested(open, closing string, n int) string {
	return strings.Repeat(open, n) + "1" + strings.Repeat(closing, n)
}

// deepBodies are bodies under the 256 KiB limit that nest too deep to parse.
var deepBodies = map[string]struct{ src, want string }{
	"brackets":     {strings.Repeat("[", 250_000), "opening brackets"},
	"parens":       {strings.Repeat("(", 250_000), "opening brackets"},
	"closed":       {nested("[", "]", 79_000), "levels deep"},
	"calls":        {nested("f(", ")", 60_000), "levels deep"},
	"objects":      {nested("x={a:", "}", 40_000), "levels deep"},
	"blocks":       {nested("{", "}", 60_000), "levels deep"},
	"functions":    {nested("(function(){return ", "})", 12_000), "levels deep"},
	"templates":    {nested("`${", "}`", 40_000), "levels deep"},
	"arrows":       {nested("a=>", "", 60_000), "levels deep"},
	"arrow lines":  {nested("a=>\n", "", 50_000), "levels deep"},
	"labels":       {nested("a:", "", 100_000), "levels deep"},
	"label blocks": {nested("a:if(1)", "", 30_000), "levels deep"},
	"parameters":   {nested("(a=", ")=>1", 40), "parameter defaults"},
	"async params": {nested("async(a=", ")=>1", 40), "parameter defaults"},
	"param member": {nested("(a=", ").b=>1", 40), "parameter defaults"},
	"yields":       {"function*g(){" + nested("[yield ++++", "", 40), "yield"},
	// Each / divides here, though the token before it can also come before a
	// regular expression.
	"divided function": {"x=function(){}/(" + nested("(a=", ")=>1", 40) + ")/1", "parameter defaults"},
	"divided class":    {"x=class{}/(" + nested("(a=", ")=>1", 40) + ")/1", "parameter defaults"},
	"divided await":    {"await/(" + nested("(a=", ")=>1", 40) + ")/1", "parameter defaults"},
	"divided yield":    {"yield/(" + nested("[", "]", 600) + ")/1", "levels deep"},
	"hashbang":         {"#!`\n(" + nested("(a=", ")=>1", 40) + ")//`", "parameter defaults"},
	// And here it starts a regular expression.
	"regexp after ++":      {`++/"/.x+(` + nested("(a=", ")=>1", 40) + ")", "parameter defaults"},
	"regexp after newline": {"var x\n/\"/.y+(" + nested("(a=", ")=>1", 40) + ")", "parameter defaults"},
	"open class":           {"x = /[/*\n(" + nested("(a=", ")=>1", 40) + ")", "parameter defaults"},
	"no-break space":       {"x={}\u00a0/(" + nested("(a=", ")=>1", 40) + ")/1", "parameter defaults"},
	// goja takes U+0085 for a space, and an escape for a part of a name.
	"next line":        {"x=\u0085/\"/.y+(" + nested("(a=", ")=>1", 60) + ")//\"", "parameter defaults"},
	"escaped name":     {`x=\u{61}do/(` + nested("(a=", ")=>1", 60) + ")/g", "parameter defaults"},
	"escaped keyword":  {`x=\u{69}f/(` + nested("(a=", ")=>1", 60) + ")/g", "parameter defaults"},
	"private yields":   {"class A{#x;*g(){" + strings.Repeat("yield#x in ", 40) + "a}}", "yield"},
	"separated number": {`x=1\u{61}/"/.y+(` + nested("(a=", ")=>1", 60) + `)//"`, "not allowed here"},
	"after regexp":     {`x = /["'` + "`" + `/]/g;` + strings.Repeat("[", 79_000), "levels deep"},
}

func TestCompileBody_RefusesDeepNesting(t *testing.T) {
	if name := os.Getenv(crashCaseEnv); name != "" {
		hangGuard()
		if _, err := Validate(deepBodies[name].src); err == nil {
			t.Fatal("accepted")
		}
		return
	}
	// Without the check two of these end the process, and the others never end.
	for _, name := range []string{"brackets", "parens", "next line", "escaped name"} {
		if out, err := runCrashCase(t, name); err != nil {
			t.Fatalf("%s: validating the body ended the process: %v\n%s", name, err, out)
		}
	}
	for name, tc := range deepBodies {
		t.Run(name, func(t *testing.T) {
			if len(tc.src) > MaxSource {
				t.Fatalf("the case is %d bytes, over the size a body may have", len(tc.src))
			}
			start := time.Now()
			_, err := Validate(tc.src)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one that says %q", err, tc.want)
			}
			if d := time.Since(start); os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" && d > 5*time.Second {
				t.Errorf("refusing took %s", d)
			}
		})
	}
}

// runCrashCase runs the calling test alone in a child process, for one case.
func runCrashCase(t *testing.T, name string) (string, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
	cmd.Env = append(os.Environ(), crashCaseEnv+"="+name)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	s := out.String()
	return s[:min(len(s), 400)], err
}

// A source whose brackets do not match is not handed to the parser, which would
// go on after the error and nest what the check read otherwise.
func TestCompileBody_RefusesUnmatchedBracketsBeforeTheParser(t *testing.T) {
	for _, src := range []string{"f(", "f)", "f(]", "{ [1, 2 }", "`${a", "`a", "'a\n'", "/* a", "a = {b: (1}", "var [...["} {
		if err := checkNesting(src); !errors.Is(err, errUnclosed) {
			t.Errorf("checkNesting(%q) = %v, want %v", src, err, errUnclosed)
		}
	}
	if err := checkNesting("x => => 2"); !errors.Is(err, errArrow) {
		t.Errorf("err = %v, want %v", err, errArrow)
	}
	if err := checkNesting(strings.Repeat("[", maxOpeners+1)); err == nil || !strings.Contains(err.Error(), "opening brackets") {
		t.Errorf("err = %v, want the bracket count refused", err)
	}
}

func TestCompileBody_AcceptsHonestCode(t *testing.T) {
	var cases, asi, elseIf, table strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&cases, "case C%d:\n", i)
		fmt.Fprintf(&asi, "var f%d = a => b => a + b\nlabel%d: for (;;) { break label%d }\n", i, i, i)
		if i < 1900 {
			fmt.Fprintf(&elseIf, "if (x === %d) { y = %d } else ", i, i)
		}
		fmt.Fprintf(&table, "[%d, [1, {a: 1}]],\n", i)
	}
	for name, src := range map[string]string{
		"nested 200 deep":   nested("[", "]", 200),
		"callbacks":         nested("f(function () { return ", " })", 100),
		"switch":            "switch (x) {\n" + strings.ReplaceAll(cases.String(), "C", "") + "}",
		"no semicolons":     asi.String(),
		"else if chain":     elseIf.String() + "{ y = 0 }",
		"data table":        "var t = [" + table.String() + "]",
		"concatenation":     `"a"` + strings.Repeat(` + "a"`, 1900),
		"ternary chain":     strings.Repeat("x ? 1 : ", 1900) + "0",
		"names":             "var été = 1, \\u0061b = été, 变量 = {\\u{69}f: 1}; class A { #x = 1; has(o) { return #x in o } }",
		"numbers":           "x = [0, .5, 1., 1.5e+3, 0x1F, 0b1, 0o7, 1_000, 10n, 017, 1..toString(), 1.5.toFixed(1), 0.1.a]",
		"counted repeats":   strings.Repeat("x = /^(?:[a-z0-9-]{1,63}\\.){1,8}[a-z]{2,63}$/i.test(s);\n", 100),
		"long texts":        "x = [/^.{1,5000}$/, /^[\\s\\S]{0,100000}$/, /[\\u4e00-\\u9fff\\u0400-\\u04ff]{1,1000}/i]",
		"unbalanced text":   strings.Repeat(`x = "((([[["; x = '{{{'; /* ((( */ // [[[`+"\n", 1000),
		"unbalanced regexp": strings.Repeat(`x = s.replace(/[(\[{"'/]/g, "").split(/\(/); if (x) /[(]"/.test(s);`+"\n", 1000),
		"divisions":         strings.Repeat("x = (a) / b / c[0] / 2; x /= 2; x = a++ / 2;\n", 1000),
		"template text":     "x = `" + strings.Repeat("((( ${a + `[[[ ${b}`} }", 1000) + "`",
		"regexps after }":   strings.Repeat("if (x) { y() }\n/[a-z(]+['\"]/.test(s) && z()\n", 500),
		"wrapped divisions": strings.Repeat("x = total(a)\n  / count(b) / 2\n", 500),
		"generators":        strings.Repeat("function* g() { const a = yield f(yield 1); yield* h(function* () { yield a }) }\n", 200),
		"default params":    "f((a, b = (c) => c) => b(a))",
	} {
		if _, err := Validate(src); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// goja's own loader would read the file a source-map comment names.
func TestCompileBody_ReadsNoSourceMapFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-a-map")
	if err := os.WriteFile(path, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := "function run() {}\n//# sourceMappingURL=file://" + path
	if _, err := goja.Compile("x", src, false); err == nil {
		t.Fatal("goja did not read the file; the case tests nothing")
	}
	if _, err := Validate(src); err != nil {
		t.Errorf("the source map's file was read: %v", err)
	}
}

// recursions go through native code on every level, so each uses the
// goroutine's stack.
var recursions = map[string]string{
	"toJSON":   `function f() { return JSON.stringify({toJSON: f}); } f();`,
	"map":      `function f() { return [1].map(f); } f();`,
	"toString": `var o = {toString: function () { return "" + o; }}; "" + o;`,
	"valueOf":  `var o = {valueOf: function () { return o + 1; }}; o + 1;`,
	"getter":   `var o = {get a() { return o.a; }}; o.a;`,
	"proxy":    `var p = new Proxy({}, {get: function () { return p.x; }}); p.x;`,
	"apply":    `function f() { return f.apply(null, arguments); } f(1);`,
	"bind":     `function f() { return f.bind(null)(); } f();`,
	"reflect":  `function f() { return Reflect.apply(f, null, []); } f();`,
	"replace":  `function f() { return "a".replace(/a/, f); } f();`,
	"class":    `class A { constructor() { new A(); } } new A();`,
}

func runRecursion(t *testing.T, name string) string {
	t.Helper()
	p := New(Config{RunTimeout: 2 * time.Minute})
	return runErr(t, p, providers.RunMeta{AgentName: "recurse", CodeBody: "function run() { " + recursions[name] + " }"})
}

func TestCodeJS_RunawayRecursionFailsTheRun(t *testing.T) {
	if name := os.Getenv(crashCaseEnv); name != "" {
		runRecursion(t, name)
		return
	}
	// Without the limit this one ends the process within the run's budget.
	if out, err := runCrashCase(t, "toJSON"); err != nil {
		t.Fatalf("the body ended the process: %v\n%s", err, out)
	}
	for name := range recursions {
		if got := runRecursion(t, name); !strings.HasPrefix(got, "code_agent_threw:") || !strings.Contains(got, "more than 2000 deep") {
			t.Errorf("%s: err = %q, want the call-depth limit", name, got)
		}
	}
}

func TestCodeJS_DeepHonestRecursionRuns(t *testing.T) {
	p := New(Config{})
	ctx := providers.WithRunMeta(context.Background(), providers.RunMeta{AgentName: "sum",
		CodeBody: `function sum(n) { return n === 0 ? 0 : n + sum(n - 1); } function run() { return String(sum(1500)); }`})
	ch, err := p.Call(ctx, providers.Request{})
	if err != nil {
		t.Fatal(err)
	}
	var text string
	for ev := range ch {
		text += ev.Text + ev.Error
	}
	if text != "1125750" {
		t.Errorf("got %q, want 1125750", text)
	}
}

// A body cannot build code from a string: goja would parse it unchecked.
func TestSandbox_InheritedFunctionConstructorsRefuse(t *testing.T) {
	rt := goja.New()
	hardenSandbox(rt, 1, 1)
	for _, fn := range []string{"function () {}", "function* () {}", "async function () {}", "class {}", "() => 1", "Object.assign"} {
		for _, call := range []string{"(%s).constructor('return 1')", "new ((%s).constructor)('return 1')"} {
			_, err := rt.RunString(fmt.Sprintf(call, fn))
			if err == nil || !strings.Contains(err.Error(), "EvalError") {
				t.Errorf("%s: err = %v, want an EvalError", fmt.Sprintf(call, fn), err)
			}
		}
	}
	v, err := rt.RunString(`var f = async function () {}; [f.constructor.name, f instanceof f.constructor, (function () {}).constructor.name].join()`)
	if err != nil || v.String() != "AsyncFunction,true,Function" {
		t.Errorf("got %v, %v", v, err)
	}
}

// The check must see whatever goja sees in a source that parses. So put
// parameter lists nested past the limit between random tokens, most of them
// chosen to confuse a "/" with a string's or a regular expression's end: when
// goja parses the source and finds the arrow functions in it, the check must
// have refused it.
func TestCheckNesting_SeesWhatGojaParses(t *testing.T) {
	tokens := []string{"/", "/", "/", `"`, "'", "`", `/"/`, `/'/g`, "/`/", "/[/]/", "/[(]/", "/[", `/\//`, "/=", "//", "/*", "*/", "\n", "\n", " ", "\u00a0", "\u2028",
		"x", "y", "1", ".5", "1.", "=", "+", "++", "--", "!", "?", ":", "=>", ",", ";", ".", "?.", "...", "`${", "(", ")", "[", "]", "{", "}",
		"function(){}", "function f(){}", "class{}", "class A{}", "class A extends ", "{}", "x={}", "()=>{}", "if(x)", "while(x)", "for(x of ", "else ", "do ", "do x\nwhile(y)",
		"\u0085", "\ufeff", "\u3000", "/*\u2028*/", "/*\n*/", `\u{61}`, `\u0061`, `\u{69}f`, `\u006ff`, "\u00e9", "a\u200c", `\u{61`, `\u00`, "#x", "#x in ", "yield#x in ", "\u2022", "@", "0x1f", "1_0n", "1e", "08", "1.a",
		"yield ", "await ", "of", "return ", "typeof ", "var x", "let ", "async ", "static ", "get ", "break", "case 1:", "switch(x){", "x:", "x.if", "function*g(){", "async function h(){"}
	limit := nested("(a=", ")=>1", maxRereads+1)
	const mark = "(m=>1)"
	rng := rand.New(rand.NewPCG(1, 2))
	soup := func(b *strings.Builder) {
		for range rng.IntN(7) {
			b.WriteString(tokens[rng.IntN(len(tokens))])
		}
	}
	n := 100_000
	if testing.Short() {
		n = 30_000
	}
	seen := 0
	for range n {
		var b strings.Builder
		if rng.IntN(8) == 0 {
			b.WriteString("#!")
		}
		soup(&b)
		at := b.Len()
		b.WriteString(mark)
		soup(&b)
		src := b.String()
		prog, err := parseOrPanic(src)
		if err == nil {
			// goja takes a switch that is never closed for a whole one.
			_, open := parseOrPanic(src + "\n}")
			if err := checkNesting(src); err != nil && open != nil {
				t.Fatalf("goja parses %q; the check refuses it: %v", src, err)
			}
		}
		if err != nil || !holdsArrowAt(reflect.ValueOf(prog.Body), at+2) {
			continue
		}
		seen++
		if deep := strings.Replace(src, mark, "("+limit+")", 1); checkNesting(deep) == nil {
			t.Fatalf("goja reads the code in %q; the check does not", src)
		}
	}
	if seen < n/200 {
		t.Errorf("only %d of %d sources parsed; the test proves little", seen, n)
	}
	t.Logf("%d of %d sources parsed with the code in place", seen, n)
}

// holdsArrowAt reports whether an AST holds an arrow function starting at idx.
func holdsArrowAt(v reflect.Value, idx int) bool {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() || v.Type() == reflect.TypeFor[*file.File]() {
			return false
		}
		if fn, ok := v.Interface().(*ast.ArrowFunctionLiteral); ok && int(fn.Start) == idx {
			return true
		}
		return holdsArrowAt(v.Elem(), idx)
	case reflect.Slice:
		for i := range v.Len() {
			if holdsArrowAt(v.Index(i), idx) {
				return true
			}
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() && holdsArrowAt(v.Field(i), idx) {
				return true
			}
		}
	}
	return false
}

// parseOrPanic is goja.Parse with its panics on malformed sources as errors.
func parseOrPanic(src string) (prog *ast.Program, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return goja.Parse("x", src)
}

// The bound on the stack must hold for goja's parser and compiler alone,
// whatever the scan makes of a source, so the scan is left out here.
func TestMaxOpeners_KeepsGojaWithinItsStack(t *testing.T) {
	const size = MaxSource
	sources := map[string]string{
		"unary":            strings.Repeat("!", size-1) + "a",
		"assignments":      strings.Repeat("a=", size/2-1) + "1",
		"comparisons":      strings.Repeat("a<", size/2-1) + "1",
		"tagged templates": "a" + strings.Repeat("``", size/2-1),
		"calls":            strings.Repeat("a(", maxOpeners) + strings.Repeat(")", maxOpeners),
		"members":          strings.Repeat("a[", maxOpeners) + "1" + strings.Repeat("]", maxOpeners),
		"open brackets":    strings.Repeat("[", maxOpeners) + strings.Repeat("!", size-maxOpeners),
		"open parentheses": strings.Repeat("(", maxOpeners) + strings.Repeat("a=", (size-maxOpeners)/2),
		"matched brackets": strings.Repeat("[", maxOpeners) + strings.Repeat("!", size-2*maxOpeners-1) + "1" + strings.Repeat("]", maxOpeners),
		"objects":          "x=" + strings.Repeat("{a:", 65_000) + "1" + strings.Repeat("}", 65_000),
		"templates":        strings.Repeat("`${", 52_000) + "1" + strings.Repeat("}`", 52_000),
	}
	if name := os.Getenv(crashCaseEnv); name != "" {
		if prog, err := parseOrPanic(sources[name]); err == nil {
			// A refusal leaves a part of the constants; the depth is the same.
			_ = prepare(prog)
			_, _ = goja.CompileAST(prog, false)
		}
		return
	}
	for name := range sources {
		if out, err := runCrashCase(t, name); err != nil {
			t.Errorf("%s: the process died: %v\n%s", name, err, out)
		}
	}
}

// hangGuard ends a child process that would never end by itself. It is no
// timing check, so LOOMCYCLE_TEST_SKIP_TIMING does not turn it off: the cases
// under it take milliseconds or years.
func hangGuard() {
	time.AfterFunc(20*time.Second, func() { panic("still compiling after 20 s") })
}

// goja's compiler works out constant expressions itself, with no limit: a short
// body could take all memory when it was created, in code that never runs.
func TestCompileBody_WorksOutNoConstantExpression(t *testing.T) {
	bodies := map[string]string{
		"shift left":          `x = 1n << (1n << 36n)`,
		"shift right":         `x = 1n >> -(1n << 36n)`,
		"power":               `x = 9n ** 9n ** 9n`,
		"code that never run": `function run() {} function u() { return 1n << (1n << 41n) }`,
		"in a condition":      `if (1n << (1n << 36n)) { x = 1 }`,
		"in a key":            `x = {[1n << (1n << 36n)]: 1}`,
		"in a class":          `class A { static x = 1n << (1n << 36n); [2n ** (2n ** 40n)]() {} }`,
		"in a template":       "x = `${1n << (1n << 36n)}`",
		"in a default":        `var f = (a = 1n << (1n << 36n)) => a`,
		"under a unary":       `x = !(1n << (1n << 36n))`,
		"chain of ??":         "x = " + strings.Repeat("1 ?? ", 60) + "1",
		"chain of ||":         "x = " + strings.Repeat("0 || ", 60) + "1",
		"chain of &&":         "x = " + strings.Repeat("1 && ", 60) + "1",
	}
	if name := os.Getenv(crashCaseEnv); name != "" {
		debug.SetMemoryLimit(1 << 30)
		hangGuard()
		if _, err := CompileBody("index.js", bodies[name]); err != nil {
			t.Error(err)
		}
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		if m.TotalAlloc > 1<<30 {
			t.Errorf("compiling allocated %d MiB", m.TotalAlloc>>20)
		}
		return
	}
	for name := range bodies {
		if out, err := runCrashCase(t, name); err != nil {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
}

// Leaving the operators for run time must not change what they give.
func TestCompileBody_ConstantExpressionsKeepTheirValue(t *testing.T) {
	src := `"use strict"; [1 + 2 * 3 - -4, "a" + 1 + null, !0, !"", typeof 1, typeof null, void 0, ~5, +"7", -2 ** 0 || 8,
		1 ?? 2, null ?? 2, 0 || "x", 1 && "y", 2n ** 10n, 1 << 4, -8 >>> 28, 1 < 2, "a" in {a: 1}, delete 1, (1, 2), 5 % 3, 1 === 1.0,
		(function () { return this === undefined })(),
		// Computed keys, whose constants give a function its name and "__proto__" its meaning.
		Object.keys({["__proto__" + ""]: null}), Object.getPrototypeOf({["__proto__" + ""]: null}) === Object.prototype,
		new (class { ["a" + "b"] = function () {} })().ab.name, new (class { ["a" + 1] = () => 1 })().a1.name,
		(class { static ["a" + "b"] = function () {} }).ab.name, (class { static [-1] = () => 1 })[-1].name,
		({["a" + "b"]: () => 1}).ab.name, ({["a" + "b"]() {}}).ab.name, (class { static ["a" + "b"]() {} }).ab.name,
		Object.getOwnPropertyDescriptor({get ["a" + "b"]() { return 1 }}, "ab").get.name].map(String).join()`
	src = strings.Replace(src, "-2 ** 0", "(-2) ** 0", 1)
	folded, err := goja.New().RunString(src)
	if err != nil {
		t.Fatal(err)
	}
	prog, err := CompileBody("index.js", src)
	if err != nil {
		t.Fatal(err)
	}
	got, err := goja.New().RunProgram(prog)
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != folded.String() {
		t.Errorf("got  %s\nwant %s", got, folded)
	}
}

// The compiler's time grows with the square of a chain's length, so the length
// is bounded. Every shape here took it 0.5 s to 6 s at a quarter of the size a
// body may have.
func TestCompileBody_BoundsChains(t *testing.T) {
	shapes := map[string]struct {
		first, link string
		nodes       int // that a link takes in the AST
	}{
		"addition":        {"a", "+a", 1},
		"concatenation":   {`"a"`, `+"a"`, 1},
		"logical":         {"a", "&&a", 1},
		"nullish":         {"a", "??a", 1},
		"optional member": {"a", "?.a", 2},
		"optional call":   {"a", "?.()", 2},
	}
	for name, sh := range shapes {
		if _, err := CompileBody("index.js", sh.first+strings.Repeat(sh.link, 2*maxLinks)); err == nil || !strings.Contains(err.Error(), "chain") {
			t.Errorf("%s: err = %v, want the chain refused", name, err)
		}
		// The most work the limit allows: chains of the full length, up to the
		// size of a body. It takes up to 1.5 s, and ten times that with -race.
		one := sh.first + strings.Repeat(sh.link, maxLinks/sh.nodes-10) + ";"
		src := strings.Repeat(one, MaxSource/len(one))
		start := time.Now()
		if _, err := CompileBody("index.js", src); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		d := time.Since(start)
		t.Logf("%s: %d bytes in %s", name, len(src), d)
		if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" && d > time.Minute {
			t.Errorf("%s: compiling took %s", name, d)
		}
	}
	for name, src := range map[string]string{
		"unary": strings.Repeat("- ", 2*maxLinks) + "a",
		"void":  strings.Repeat("void ", 2*maxLinks) + "a",
	} {
		if _, err := CompileBody("index.js", src); err == nil || !strings.Contains(err.Error(), "chain") {
			t.Errorf("%s: err = %v, want the chain refused", name, err)
		}
	}
}

func TestCompileBody_RefusesASourceOverTheLimit(t *testing.T) {
	if _, err := CompileBody("index.js", strings.Repeat(" ", MaxSource)); err != nil {
		t.Errorf("a body of the largest size was refused: %v", err)
	}
	if _, err := CompileBody("index.js", strings.Repeat("!", MaxSource)+"a"); err == nil || !strings.Contains(err.Error(), "the limit is") {
		t.Errorf("err = %v, want the size refused", err)
	}
}
