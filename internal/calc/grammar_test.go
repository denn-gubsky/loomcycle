package calc

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

func TestGrammar_ExpressionsFollowTheirRules(t *testing.T) {
	checkRules(t, []rule{
		{
			name: "precedence is that of paper",
			text: []textCase{
				{"1 + 2 * 3", "7"},
				{"(1 + 2) * 3", "9"},
				{"-2^2", "-4"},
				{"(-2)^2", "4"},
				{"2^3^2", "512"},
				{"2^-1", "0.5"},
				{"-3!", "-6"},
				{"2^3!", "64"},
				{"10 - 4 - 3", "3"},
				{"24 / 4 / 3", "2"},
				{"2 * 3 % 4", "2"},
				{"1 + 2 == 3", "true"},
				{"not 1 > 2", "true"},
				{"true or false and false", "true"},
				{"(true or false) and false", "false"},
				{"1:3 == [1, 2, 3]", "true"},
				{"1:2+1", "[1, 2, 3]"},
				{"- - 3", "3"},
				{"+3", "3"},
			},
		},
		{
			name: "% takes the divisor's sign and rem the dividend's",
			text: []textCase{
				{"7 % 3", "1"},
				{"-7 % 3", "2"},
				{"7 % -3", "-2"},
				{"-7 % -3", "-1"},
				{"mod(-7, 3)", "2"},
				{"rem(-7, 3)", "-1"},
				{"rem(7, -3)", "1"},
				{"5.5 % 2", "1.5"},
				{"rem(-7.5, 2)", "-1.5"},
			},
		},
		{
			name: "number literals",
			text: []textCase{
				{"42", "42"},
				{"1.5", "1.5"},
				{".5", "0.5"},
				{"1e-3", "0.001"},
				{"1E3", "1000"},
				{"2.5e+2", "250"},
				{"1_000_000", "1000000"},
				{"0xff", "255"},
				{"0b1010", "10"},
				{"0o17", "15"},
			},
		},
		{
			name: "strings and their escapes",
			text: []textCase{
				{`"hi"`, "hi"},
				{`"a\"b"`, `a"b`},
				{`len("héllo")`, "5"},
				{`["x", "y"]`, `["x", "y"]`},
			},
			refuses: map[errCode][]string{codeSyntax: {`"open`, `"bad \q"`, "1 $ 2"}},
			hints:   []failCase{{"'abc'", codeSyntax, "double quotes"}},
		},
		{
			name: "a newline inside brackets and a comment do not end the statement",
			text: []textCase{
				{"sum([1,\n 2,\n 3])", "6"},
				{"max(\n1,\n5\n)", "5"},
				{"# a comment\n1 + 1 # trailing\n", "2"},
				{"[1, 2, 3,]", "[1, 2, 3]"},
			},
			refuses: map[errCode][]string{codeEmptyStatement: {"", " ; \n "}},
		},
		{
			name: "ranges include both ends",
			text: []textCase{
				{"1:5", "[1, 2, 3, 4, 5]"},
				{"1:2:10", "[1, 3, 5, 7, 9]"},
				{"10:-3:1", "[10, 7, 4, 1]"},
				{"5:1", "[]"},
				{"0:0.25:1", "[0, 0.25, 0.5, 0.75, 1]"},
				{"range(1, 3)", "[1, 2, 3]"},
				{"range(0, 1, 1/3)", "[0, 0.333333333333333, 0.666666666666667, 1]"},
				{"len(0:0.1:1.0)", "11"},
			},
			refuses: map[errCode][]string{codeDomain: {"range(1, 2, 0)"}},
		},
		{
			name: "indexing starts at 1",
			text: []textCase{
				{"v = [10, 20, 30]; v[1]", "10"},
				{"v = [10, 20, 30]; v[3]", "30"},
				{"v = [10, 20, 30]; v[2:3]", "[20, 30]"},
				{"v = [10, 20, 30]; v[[3, 1]]", "[30, 10]"},
				{"[[1, 2], [3, 4]][2][1]", "3"},
			},
			hints:   []failCase{{"v = [1, 2]; v[0]", codeIndex, "starts at 1"}},
			refuses: map[errCode][]string{codeIndex: {"[1, 2][3]", "[1, 2][-1]", "[1, 2][1.5]"}},
		},
		{
			name: "a scalar broadcasts and .* ./ .^ go element by element",
			text: []textCase{
				{"[1, 2, 3] + 1", "[2, 3, 4]"},
				{"10 - [1, 2]", "[9, 8]"},
				{"[1, 2] * 3", "[3, 6]"},
				{"3 * [1, 2]", "[3, 6]"},
				{"[1, 2] / 4", "[0.25, 0.5]"},
				{"[1, 2] + [10, 20]", "[11, 22]"},
				{"[1, 2] .* [3, 4]", "[3, 8]"},
				{"[1, 2] ./ [4, 8]", "[0.25, 0.25]"},
				{"[1, 2, 3] .^ 2", "[1, 4, 9]"},
				{"2 .^ [1, 2]", "[2, 4]"},
				{"-[1, 2]", "[-1, -2]"},
				{"[5, 7] % 3", "[2, 1]"},
				{"[[1, 2], [3, 4]] * 2", "[[2, 4], [6, 8]]"},
				{"2.*3", "6"},
			},
			refuses: map[errCode][]string{codeShape: {"[1, 2] + [1, 2, 3]"}},
			hints: []failCase{
				{"[1, 2] * [3, 4]", codeType, ".*"},
				{"[1, 2] * [3, 4]", codeType, "dot(a, b)"},
				{"[1, 2, 3] ^ 2", codeType, ".^"},
				{"1 / [1, 2]", codeType, "./"},
			},
		},
		{
			name: "functions are values",
			text: []textCase{
				{"f(x) = x^2 + 1; f(3)", "10"},
				{"g = x -> x * 2; g(5)", "10"},
				{"h = (a, b) -> a + b; h(2, 3)", "5"},
				{"(x -> x + 1)(1)", "2"},
				{"k = () -> 7; k()", "7"},
				{"add(a) = b -> a + b; add(2)(3)", "5"},
				{"f(x) = x + 1; g(x) = f(x) * 2; g(1)", "4"},
				{"map([1, 2, 3], x -> x^2)", "[1, 4, 9]"},
				{"map(x -> x + 1, [1, 2])", "[2, 3]"},
				{"map([1, 4], sqrt)", "[1, 2]"},
				{"f(x) = x + 1", "function f(x)"},
			},
			refuses: map[errCode][]string{
				codeArity:  {"f(x, y) = x; f(1)"},
				codeSyntax: {"f(2) = 3", "f(x, x) = x"},
			},
		},
		{
			name: "recursion is refused with a hint",
			text: []textCase{{"f(f) = f + 1; f(1)", "2"}}, // a parameter that shadows the function is no self-call
			hints: []failCase{
				{"f(n) = if(n == 0, 1, n * f(n - 1))", codeRecursion, "reduce"},
				{"f = n -> f(n)", codeRecursion, "reduce"},
				{"f(x) = g(x); g(x) = f(x); f(1)", codeRecursion, "reduce"},
				{"g = f -> f(f); g(g)", codeRecursion, "reduce"},
				// Calling the built-in the function is named after is a self-call too.
				{"sum(x) = sum(x) * 2", codeRecursion, "built-in sum"},
				{"sum = x -> sum(x) * 2", codeRecursion, "built-in sum"},
			},
		},
		{
			name: "if is lazy and booleans short-circuit",
			text: []textCase{
				{"if(true, 1, 1/0)", "1"},
				{"if(false, 1/0, 2)", "2"},
				{"x = 0; x != 0 and 1/x > 2", "false"},
				{"x = 0; x == 0 or 1/x > 2", "true"},
			},
			refuses: map[errCode][]string{codeType: {"1 and true"}, codeArity: {"if(true, 1)"}},
			hints:   []failCase{{"if(1, 2, 3)", codeType, "compare"}},
		},
		{
			name: "comparisons compare exact values",
			text: []textCase{
				{"0.1 + 0.2 == 0.3", "true"},
				{"1/3 * 3 == 1", "true"},
				{"sqrt(2)^2 == 2", "false"},
				{"0.5 == sqrt(0.25)", "true"},
				{`"a" < "b"`, "true"},
				{"[1, 2] == [1, 2]", "true"},
				{"[1, 2] != [1, 3]", "true"},
				{`1 == "1"`, "false"},
				{"2 >= 2", "true"},
			},
			refuses: map[errCode][]string{codeType: {"[1] < [2]", "sin == cos"}},
			hints:   []failCase{{"1 < 2 < 3", codeSyntax, "and"}},
		},
		{
			// Variables and functions live in separate namespaces: a name
			// followed by `(` is a call, which takes the user's function of
			// that name if there is one and the built-in otherwise; a bare
			// name is the user's variable.
			name: "a variable named like a built-in keeps the built-in callable",
			text: []textCase{
				{"sum = 10; sum", "10"},
				{"min = 2; max = 5; max - min", "3"},
				{"sum = 10; sum([1, 2]) + sum", "13"},
				{"count = 3; count([1, 2, 3, 4], x -> x > 1) * count", "9"},
				{"min = 2; min([5, min, 9])", "2"},
				{"log = 100; log(log, 10)", "2"},
				{"rate = 0.06/12; abs(rate(24, pmt(rate, 24, 5000), 5000) - rate) < 1e-12", "true"},
				{"f(sum) = sum([sum, 1]); f(4)", "5"}, // a parameter does not hide the built-in call either
			},
		},
		{
			name: "a user function shadows the built-in for the calls after it",
			text: []textCase{
				{"sum(a, b) = a * b; sum(3, 4)", "12"},
				{"count = x -> x + 100; count(1)", "101"},
				{"log(x) = x - 1; map([1, 2], log)", "[0, 1]"},
				{"a = sum([1, 2]); sum(x) = 0; a + sum(5)", "3"},
			},
		},
		{
			name: "implicit multiplication is refused with what to write",
			hints: []failCase{
				{"2x", codeSyntax, "write `2*x`"},
				{"x = 1; 2x", codeSyntax, "write `2*x`"},
				{"3pi", codeSyntax, "write `3*pi`"},
				{"2(3)", codeSyntax, "`*`"},
				{"x = 2; x(3)", codeType, "`x*(...)`"},
				{"2 x", codeSyntax, "`*`"},
				{"(1)(2)", codeSyntax, "`*`"},
			},
		},
		{
			name: "common slips get a teaching hint",
			hints: []failCase{
				{"2 ** 3", codeSyntax, "power is `^`"},
				{"if(1 = 1, 2, 3)", codeSyntax, "use `==`"},
				{"1 = 2", codeSyntax, "use `==`"},
				{"sqr(4)", codeUnknownFunc, "sqrt"},
				{"rank([[1, 2], [3, 4]])", codeType, "matrank(A)"},
				{"xx + 1", codeUnknownName, "assign"},
				{"x = 1; xy", codeUnknownName, "did you mean"},
				// A bare i or j is an ordinary name; the imaginary unit is 1i.
				{"2 * i + 1", codeUnknownName, "write 1i"},
				{"j", codeUnknownName, "write 1i"},
			},
		},
	})
}

func TestGrammar_StatementsReturnTheLastValueAndAssignments(t *testing.T) {
	r := mustEval(t, "x = 2\ny = x * 3; z = y + 1\nz * 2")
	if got := fmt.Sprint(r.Assigned); r.Text != "14" || got != "map[x:2 y:6 z:7]" {
		t.Errorf("result %q, assigned %s", r.Text, got)
	}
	if r := mustEval(t, "x = 1; x = x + 1"); fmt.Sprint(r.Assigned) != "map[x:2]" {
		t.Errorf("a name assigned twice = %v, want its last value", r.Assigned)
	}
	// A variable that shares a built-in's name is reported like any other.
	if r := mustEval(t, "sum = 10; total = sum([1, 2]) + sum"); fmt.Sprint(r.Assigned) != "map[sum:10 total:13]" {
		t.Errorf("assigned = %v, want sum and total", r.Assigned)
	}
	if r := mustEval(t, "f(x) = x + 1"); r.Type != "function" {
		t.Errorf("a definition's type = %s", r.Type)
	}
}

func TestGrammar_KeywordsAndConstantsStayReserved(t *testing.T) {
	for _, name := range []string{"if", "pi", "e", "tau", "phi"} {
		for _, expr := range []string{name + " = 3", name + "(x) = x", "f(" + name + ") = 1"} {
			wantCode(t, expr, codeReservedName)
		}
	}
	// The other keywords are operators or literals: they cannot even parse
	// as a name, so any refusal is right; an evaluation is not.
	for _, name := range []string{"true", "false", "and", "or", "not"} {
		if _, err := evalExpr(name + " = 3"); err == nil {
			t.Errorf("Eval(%q) succeeded, want a refusal", name+" = 3")
		}
	}
}

// Names a model brought from other tools (Python, R, SciPy, Excel, NumPy) in
// the two Calc help measurements. Each must keep answering with the name of
// the function to use.
func TestGrammar_NamesFromOtherToolsGetTheCalcName(t *testing.T) {
	for to, from := range map[string]string{
		"log":                       "ln",
		"modpow":                    "powmod",
		"correlation":               "correl corr pearson",
		"range":                     "seq",
		"workdays":                  "networkdays",
		"addworkdays":               "workday",
		"addmonths":                 "edate",
		"normcdf":                   "normal_cdf normalcdf norm_cdf pnorm",
		"norminv":                   "normal_inv norm_ppf qnorm",
		"normpdf":                   "normal_pdf dnorm",
		"poisscdf":                  "poisson_cdf ppois",
		"poisspdf":                  "poisson_pdf dpois",
		"binomcdf":                  "binom_cdf pbinom",
		"tinv":                      "invT t_inv qt tppf",
		"chi2inv":                   "invchisq chi2_inv qchisq",
		"inv":                       "inverse",
		"trace":                     "tr",
		"len":                       "length size_of",
		"factor":                    "factors",
		"datediff":                  "days_between daysbetween",
		"re":                        "real",
		"im":                        "imag",
		"arg":                       "angle",
		"polyroots":                 "roots",
		`variance(x, "population")`: "pvariance",
		`stdev(x, "population")`:    "pstdev",
	} {
		for _, name := range strings.Fields(from) {
			if err := wantCode(t, name+"(1)", codeUnknownFunc); err != nil && err.Hint != "use "+to {
				t.Errorf("%s: hint %q, want use %s", name, err.Hint, to)
			}
		}
	}
	if err := wantCode(t, "list(1, 2, 3)", codeUnknownFunc); err != nil && !strings.Contains(err.Hint, "[1, 2, 3]") {
		t.Errorf("list: hint %q", err.Hint)
	}
}

// An alias hint must name a function that exists, and an alias must not be
// a function itself (it would never be reached, and its hint would lie).
func TestGrammar_AliasHintsNameARealFunction(t *testing.T) {
	for from, to := range aliases {
		if builtinIndex[to] == nil {
			t.Errorf("alias %s points at %s, which is not a function", from, to)
		}
		if builtinIndex[from] != nil {
			t.Errorf("alias %s is itself a function", from)
		}
	}
	// A hint written as a call form must call a function that exists, and
	// its name must not be a function or a plain alias.
	callIn := regexp.MustCompile(`([a-z][a-z0-9_]*)\(`)
	for from, hint := range aliasHints {
		if builtinIndex[from] != nil || aliases[from] != "" {
			t.Errorf("alias %s is also a function or a plain alias", from)
		}
		for _, m := range callIn.FindAllStringSubmatch(hint, -1) {
			if builtinIndex[m[1]] == nil {
				t.Errorf("alias %s: hint %q calls %s, which is not a function", from, hint, m[1])
			}
		}
	}
}

func TestGrammar_ErrorPositionPointsAtTheProblem(t *testing.T) {
	for expr, code := range map[string]errCode{"1 + 2x": codeSyntax, "1 + nosuch(2)": codeUnknownFunc} {
		if err := wantCode(t, expr, code); err != nil && err.Pos != 4 {
			t.Errorf("%s: pos = %d, want 4", expr, err.Pos)
		}
	}
}

// A name that is both a variable and a built-in is suggested once.
func TestGrammar_ANameIsSuggestedOnce(t *testing.T) {
	if e := mustFail(t, "sum = 1; sun", codeUnknownName); strings.Count(e.Hint, "sum") != 1 {
		t.Errorf("hint = %q, want one sum", e.Hint)
	}
}
