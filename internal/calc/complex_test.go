package calc

import (
	"context"
	"encoding/json"
	"math/cmplx"
	"testing"
)

func TestComplex_NumbersFollowTheirRules(t *testing.T) {
	checkRules(t, []rule{
		{
			name: "the suffix i on a number makes it imaginary",
			text: []textCase{
				{"2i", "2i"},
				{"1.5i", "1.5i"},
				{"3e2i", "300i"},
				{"1_000i", "1000i"},
				{".5i", "0.5i"},
				{"0i", "0i"},
				{"3 + 2i", "3+2i"},
				{"3 - 2i", "3-2i"},
				{"-2i", "-2i"},
				{"2i.*[1, 2]", "[2i, 4i]"},
			},
			refuses: map[errCode][]string{codeOverflow: {"1e400i"}},
		},
		{
			// The owner's ruling: only the numeric suffix makes an imaginary
			// number, so no expression written before it changes.
			name: "the bare name i stays an ordinary variable",
			text: []textCase{
				{"i = 4; 2*i", "8"},
				{"sum(map([1, 2, 3], i -> i * 2))", "12"},
				{"f(i) = i + 1; f(2)", "3"},
			},
			hints: []failCase{{"i", codeUnknownName, "write 1i"}},
		},
		{
			name: "other letters after a number stay refused as one word",
			details: []failCase{
				{"2in", codeSyntax, "`2in` is not a number: no implicit multiplication"},
				{"2pi", codeSyntax, "`2pi` is not a number: no implicit multiplication"},
				{"2ii", codeSyntax, "`2ii` is not a number: no implicit multiplication"},
				{"2i2", codeSyntax, "`2i2` is not a number: no implicit multiplication"},
				{"3e2in", codeSyntax, "`3e2in` is not a number: no implicit multiplication"},
			},
			// The radix literals read letters as digits, so an i there is
			// malformed.
			refuses: map[errCode][]string{codeSyntax: {"2 in", "0x1i"}},
		},
		{
			// Worked by hand: (1+2i)(3-i) = 3 - i + 6i + 2 = 5+5i;
			// (1+2i)/(3-4i) = (1+2i)(3+4i)/25 = (-5+10i)/25.
			name: "arithmetic",
			text: []textCase{
				{"(1+2i) * (3-1i)", "5+5i"},
				{"(1+2i) / (3-4i)", "-0.2+0.4i"},
				{"(1+2i)^2", "-3+4i"},
				{"(1+1i)^8", "16+0i"},
				{"2i^-1", "-0.5i"},
				{"0i^0", "1+0i"},
				{"-(3+2i)", "-3-2i"},
				{"+(3+2i)", "3+2i"},
				{"2i - 2i", "0i"},
				{"pow(1i, 2)", "-1+0i"},
				{"1 / 3 + 1i", "0.333333333333333+1i"},
			},
			refuses: map[errCode][]string{
				codeDivZero:  {"1 / 0i", "0i ^ -1"},
				codeOverflow: {"(1e200 + 1e200i)^4"},
			},
			hints: []failCase{{"5i % 2", codeType, "re(z)"}},
		},
		{
			name: "a zero imaginary part stays complex until re",
			text: []textCase{{"1i * 1i", "-1+0i"}, {"conj(3-2i)", "3+2i"}, {"complex(3, -2)", "3-2i"}},
			float: []textCase{
				{"re(1i * 1i)", "-1"}, {"re(3-2i)", "3"}, {"im(3-2i)", "-2"}, {"abs(3+4i)", "5"},
				{"re([1+2i, 3])", "[1, 3]"},
			},
			exact: []textCase{ // re, im and conj of a real number keep it exact
				{"re(1/3) + im(5)", "0.333333333333333"}, {"re(7)", "7"}, {"im(7)", "0"}, {"conj(7)", "7"}, {"arg(7)", "0"},
			},
		},
		{
			// Reference values from Python's cmath (CPython 3.12):
			// cmath.sqrt(-4) = 2j; cmath.log(-1) = 3.141592653589793j;
			// cmath.exp(1j*pi) = (-1+1.2246467991473532e-16j); cmath.asin(2)
			// = (1.5707963267948966+1.3169578969248166j); cmath.sin(1j) =
			// 1.1752011936438014j; cmath.phase(-1+0j) = pi;
			// cmath.log10(-100) = (2+1.3643763538418412j); cmath.cos(1+1j) =
			// (0.8337300251311491-0.9888977057628651j). Rounded, so the last
			// digit, which may differ between platforms, does not decide.
			name: "elementary functions match Python's cmath",
			text: []textCase{
				{"sqrt(-4 + 0i)", "2i"},
				{"round(log(-1 + 0i), 12)", "3.14159265359i"},
				{"round(exp(pi * 1i), 12)", "-1+0i"},
				{"round(asin(2 + 0i), 12)", "1.570796326795+1.316957896925i"},
				{"round(sin(1i), 12)", "1.175201193644i"},
				{"round(arg(-1 + 0i), 12)", "3.14159265359"},
				{"round(log(8 + 0i, 2), 12)", "3+0i"},
				{"round(log10(-100 + 0i), 12)", "2+1.364376353842i"},
				{"round(cos(1+1i), 12)", "0.833730025131-0.988897705763i"},
				{"floor(1.5-1.5i)", "1-2i"},
			},
			refuses: map[errCode][]string{codeDomain: {"log(0i)"}},
		},
		{
			name: "a real argument outside the real domain is refused naming the complex call",
			hints: []failCase{
				{"sqrt(-1)", codeDomain, "sqrt(-1 + 0i)"},
				{"log(-2)", codeDomain, "log(-2 + 0i)"},
				{"log10(-2)", codeDomain, "log10(-2 + 0i)"},
				{"asin(2)", codeDomain, "asin(2 + 0i)"},
				{"acosh(0.5)", codeDomain, "acosh(0.5 + 0i)"},
				{"(-8)^(1/3)", codeDomain, "complex"},
			},
		},
		{
			name: "complex numbers have equality but no order",
			text: []textCase{
				{"2i == 2i", "true"},
				{"2i != 2i", "false"},
				{"2 + 0i == 2", "true"},
				{"2 == 2 + 0i", "true"},
				{"1/2 + 0i == 0.5", "true"},
				{"2i == 2", "false"},
				{"[1i, 2] == [1i, 2]", "true"},
				{"sort([3i, 1i], z -> im(z))", "[1i, 3i]"},
			},
			hints: []failCase{
				{"1i < 2", codeType, "re(z)"},
				{"2 > 1i", codeType, "re(z)"},
				{"1i <= 1i", codeType, "re(z)"},
				{"1i >= 0", codeType, "re(z)"},
				{"sort([1i, 2])", codeType, "re(z)"},
				{"min([1i, 2])", codeType, "re(z)"},
				{"max(1i, 2)", codeType, "re(z)"},
				{"median([1i, 2])", codeType, "re(z)"},
				{"mean([1i])", codeType, "re(z)"},
			},
		},
		{
			name: "lists and matrices work element by element",
			text: []textCase{
				{"[1i, 2] + 1", "[1+1i, 3]"},
				{"[1, 2] * 1i", "[1i, 2i]"},
				{"[1i, 2] .* [2, 3i]", "[2i, 6i]"},
				{"[[1i, 2], [3, 4]] .* 2", "[[2i, 4], [6, 8]]"},
				{"[[1i, 2], [3, 4]][1, 1]", "1i"},
				{"sqrt([-1, -4] + 0i)", "[1i, 2i]"},
				{"sum([1i, 2, 3+1i])", "5+2i"},
				{"product([1i, 1i])", "-1+0i"},
				{"unique([1i, 2i, 1i, 2, 2 + 0i])", "[1i, 2i, 2]"},
				{"count([1i, 1i, 2], 1i)", "2"},
			},
		},
		{
			// Horner in complex arithmetic: 2z² - 3z + 1 at z = 1+2i is
			// -8+2i exactly (z² = -3+4i), and z² + 1 at i is 0.
			name: "polyval takes complex points and coefficients",
			text: []textCase{
				{"polyval([2, -3, 1], 1 + 2i)", "-8+2i"},
				{"polyval([1, 0, 1], 1i)", "0i"},
				{"polyval([1, 2], [1i, 2])", "[2+1i, 4+0i]"},
				{"polyval([1i, 1], 2)", "1+2i"},
			},
			exact: []textCase{{"polyval([1, 0, 1], 2)", "5"}},
			refuses: map[errCode][]string{
				codeType:     {`polyval([1i], ["a"])`, `polyval([1i, "a"], 2)`},
				codeOverflow: {"polyval([1e308 + 1i, 0, 0], 1e308)"},
			},
		},
		{
			// NumPy's documented example: np.roots([3.2, 2, 1]) is
			// [-0.3125+0.46351241j, -0.3125-0.46351241j]; the closed form is
			// (-2 ± sqrt(4 - 12.8)) / 6.4. polyroots lists by real part, then
			// imaginary part.
			name: "polyroots matches NumPy's roots",
			text: []textCase{
				{"round(polyroots([3.2, 2, 1]), 8)", "[-0.3125-0.46351241i, -0.3125+0.46351241i]"},
				{"round(polyroots([1, -3, 2]), 12)", "[1, 2]"},
				{"round(polyroots([1, -6, 11, -6]), 10)", "[1, 2, 3]"},
				{"round(polyroots([1, 0, 1]), 12)", "[-1i, 1i]"},
				{"polyroots([1, 0, 0])", "[0, 0]"},
				{"round(polyroots([1, -1, 0]), 12)", "[0, 1]"},
				{"round(polyroots([0, 0, 1, -1]), 12)", "[1]"},
				{"polyroots([2])", "[]"},
			},
			refuses: map[errCode][]string{codeDomain: {"polyroots([0, 0])", "polyroots([])"}},
			details: []failCase{{"polyroots([1, 1i])", codeType, "real coefficients"}},
		},
		{
			// NumPy's documented example: LA.eig([[1, -1], [1, 1]]) gives
			// the eigenvalues 1+1j, 1-1j and the vectors [0.70710678,
			// -0.70710678j] and [0.70710678, 0.70710678j] (columns); sorted
			// by imaginary part, 1-1i comes first. [[1, 2], [3, 4]] is not
			// symmetric and has the real eigenvalues (5 ± sqrt(33)) / 2.
			name: "eig of a non-symmetric matrix matches NumPy",
			text: []textCase{
				{"round(eig([[1, -1], [1, 1]])[1], 12)", "[1-1i, 1+1i]"},
				{"round(eig([[1, -1], [1, 1]])[2], 8)", "[[0.70710678, 0.70710678], [0.70710678i, -0.70710678i]]"},
				{"round(eig([[1, 2], [3, 4]])[1], 12)", "[-0.372281323269, 5.372281323269]"},
				{"round(eig([[1, 2], [3, 4]])[2], 8)", "[[-0.82456484, -0.41597356], [0.56576746, -0.90937671]]"},
			},
		},
	})
}

func TestComplex_ResultIsReAndImInJSON(t *testing.T) {
	r := mustEval(t, "z = 3 - 2i; [z, 1]")
	got, _ := json.Marshal([]any{r.Result, r.Assigned["z"]})
	if string(got) != `[[{"re":3,"im":-2},1],{"re":3,"im":-2}]` {
		t.Errorf("result and assigned z = %s", got)
	}
	if r.Exact {
		t.Error("a list holding a complex number is reported exact")
	}
	// A product whose imaginary part comes out 0 keeps the complex type.
	for expr, want := range map[string]string{"2i": "complex", "1i * 1i": "complex", "re(1i * 1i)": "number"} {
		if r := mustEval(t, expr); r.Type != want || r.Exact {
			t.Errorf("%s: type %s exact %v, want %s and not exact", expr, r.Type, r.Exact, want)
		}
	}
}

// For any square matrix each returned pair satisfies A v = λ v.
func TestEig_EveryPairSatisfiesTheEigenEquation(t *testing.T) {
	a := [][]float64{{4, -2, 1, 0}, {3, 1, -1, 2}, {0, 5, 2, -3}, {1, 0, -4, 1}}
	r, err := Eval(context.Background(), Request{Expr: "eig(A)", Vars: rawVars(t, map[string]any{"A": a})})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(r.Result)
	var out [2]json.RawMessage
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	var vals []json.RawMessage
	var vecs [][]json.RawMessage
	if err := json.Unmarshal(out[0], &vals); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out[1], &vecs); err != nil {
		t.Fatal(err)
	}
	complexSeen := false
	for k := range vals {
		lambda := jsonComplex(t, vals[k])
		complexSeen = complexSeen || imag(lambda) != 0
		for i := range a {
			var av complex128
			for j := range a {
				av += complex(a[i][j], 0) * jsonComplex(t, vecs[j][k])
			}
			if d := cmplx.Abs(av - lambda*jsonComplex(t, vecs[i][k])); d > 1e-9 {
				t.Errorf("pair %d, row %d: |Av - λv| = %g", k+1, i+1, d)
			}
		}
	}
	if !complexSeen {
		t.Error("the fixture was meant to have complex eigenvalues")
	}
}

func jsonComplex(t *testing.T, raw json.RawMessage) complex128 {
	t.Helper()
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return complex(f, 0)
	}
	var c struct{ Re, Im float64 }
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("%s is neither a number nor {re, im}: %v", raw, err)
	}
	return complex(c.Re, c.Im)
}
