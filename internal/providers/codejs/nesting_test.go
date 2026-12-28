package codejs

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dop251/goja"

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
	"after regexp": {`x = /["'` + "`" + `/]/g;` + strings.Repeat("[", 79_000), "levels deep"},
}

func TestCompileBody_RefusesDeepNesting(t *testing.T) {
	if name := os.Getenv(crashCaseEnv); name != "" {
		if _, err := Validate(deepBodies[name].src); err == nil {
			t.Fatal("accepted")
		}
		return
	}
	// These two end the process on code without the check.
	for _, name := range []string{"brackets", "parens"} {
		if out, err := runCrashCase(t, name); err != nil {
			t.Fatalf("%s: validating the body ended the process: %v\n%s", name, err, out)
		}
	}
	for name, tc := range deepBodies {
		t.Run(name, func(t *testing.T) {
			if len(tc.src) > 256<<10 {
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

// After a syntax error goja reads this "/" as the start of a regular
// expression, the scan as a division: the brackets are inside a string for the
// scan and code for goja. The count of brackets holds either way.
func TestCompileBody_BracketsHiddenFromTheScanStayBounded(t *testing.T) {
	hidden := func(n int) string { return `a b /"/` + strings.Repeat("[", n) }
	if err := checkNesting(hidden(maxOpeners)); err != nil {
		t.Fatalf("the scan sees the brackets (%v); the case no longer tests the count", err)
	}
	if _, err := Validate(hidden(maxOpeners)); err == nil {
		t.Error("a body with a syntax error was accepted")
	}
	if _, err := Validate(hidden(maxOpeners + 1)); err == nil || !strings.Contains(err.Error(), "opening brackets") {
		t.Errorf("err = %v, want the bracket count refused", err)
	}
}

func TestCompileBody_AcceptsHonestCode(t *testing.T) {
	var cases, asi, elseIf, table strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&cases, "case C%d:\n", i)
		fmt.Fprintf(&asi, "var f%d = a => b => a + b\nlabel%d: for (;;) { break label%d }\n", i, i, i)
		fmt.Fprintf(&elseIf, "if (x === %d) { y = %d } else ", i, i)
		fmt.Fprintf(&table, "[%d, [1, {a: 1}]],\n", i)
	}
	for name, src := range map[string]string{
		"nested 200 deep":   nested("[", "]", 200),
		"callbacks":         nested("f(function () { return ", " })", 100),
		"switch":            "switch (x) {\n" + strings.ReplaceAll(cases.String(), "C", "") + "}",
		"no semicolons":     asi.String(),
		"else if chain":     elseIf.String() + "{ y = 0 }",
		"data table":        "var t = [" + table.String() + "]",
		"concatenation":     `"a"` + strings.Repeat(` + "a"`, 20_000),
		"ternary chain":     strings.Repeat("x ? 1 : ", 2000) + "0",
		"unbalanced text":   strings.Repeat(`x = "((([[["; x = '{{{'; /* ((( */ // [[[`+"\n", 1000),
		"unbalanced regexp": strings.Repeat(`x = s.replace(/[(\[{"'/]/g, "").split(/\(/); if (x) /[(]"/.test(s);`+"\n", 1000),
		"divisions":         strings.Repeat("x = (a) / b / c[0] / 2; x /= 2; x = a++ / 2;\n", 1000),
		"template text":     "x = `" + strings.Repeat("((( ${a + `[[[ ${b}`} }", 1000) + "`",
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
		if got := runRecursion(t, name); !strings.HasPrefix(got, "code_agent_threw:") || !strings.Contains(got, "more than 10000 deep") {
			t.Errorf("%s: err = %q, want the call-depth limit", name, got)
		}
	}
}

func TestCodeJS_DeepHonestRecursionRuns(t *testing.T) {
	p := New(Config{})
	ctx := providers.WithRunMeta(context.Background(), providers.RunMeta{AgentName: "sum",
		CodeBody: `function sum(n) { return n === 0 ? 0 : n + sum(n - 1); } function run() { return String(sum(5000)); }`})
	ch, err := p.Call(ctx, providers.Request{})
	if err != nil {
		t.Fatal(err)
	}
	var text string
	for ev := range ch {
		text += ev.Text + ev.Error
	}
	if text != "12502500" {
		t.Errorf("got %q, want 12502500", text)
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
