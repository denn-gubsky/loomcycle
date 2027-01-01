package calc

import (
	"context"
	"math"
	"slices"
	"strings"
	"testing"
)

// The functions that are Go's math functions must return the very float Go
// returns: compared at 17 digits, where formatting is the identity on a
// float64.
func TestFunctions_FloatFunctionsReturnGoMathsFloat(t *testing.T) {
	lg, _ := math.Lgamma(100.5)
	for _, c := range []struct {
		expr string
		want float64
	}{
		{"sqrt(2)", math.Sqrt(2)},
		{"cbrt(-27)", -3},
		{"cbrt(2)", math.Cbrt(2)},
		{"exp(1.5)", math.Exp(1.5)},
		{"expm1(1e-10)", math.Expm1(1e-10)},
		{"log(10)", math.Log(10)},
		{"log10(2)", math.Log10(2)},
		{"log2(3)", math.Log2(3)},
		{"log1p(1e-10)", math.Log1p(1e-10)},
		{"hypot(1e200, 1e200)", math.Hypot(1e200, 1e200)},
		{"pow(2, 0.5)", math.Pow(2, 0.5)},
		{"sin(1)", math.Sin(1)},
		{"cos(1)", math.Cos(1)},
		{"tan(1)", math.Tan(1)},
		{"asin(0.5)", math.Asin(0.5)},
		{"acos(0.5)", math.Acos(0.5)},
		{"atan(2)", math.Atan(2)},
		{"atan2(1, -1)", math.Atan2(1, -1)},
		{"sec(1)", 1 / math.Cos(1)},
		{"csc(1)", 1 / math.Sin(1)},
		{"cot(1)", 1 / math.Tan(1)},
		{"sinh(1)", math.Sinh(1)},
		{"cosh(1)", math.Cosh(1)},
		{"tanh(1)", math.Tanh(1)},
		{"asinh(1)", math.Asinh(1)},
		{"acosh(2)", math.Acosh(2)},
		{"atanh(0.5)", math.Atanh(0.5)},
		{"deg(pi)", 180},
		{"rad(180)", math.Pi},
		{"gamma(5)", 24},
		{"gamma(0.5)", math.Gamma(0.5)},
		{"gamma(-1.5)", math.Gamma(-1.5)},
		{"lgamma(100.5)", lg},
		{"beta(2, 3)", 1.0 / 12},
		{"erf(0.5)", math.Erf(0.5)},
		{"erfc(0.5)", math.Erfc(0.5)},
		{"erfinv(0.5)", math.Erfinv(0.5)},
		{"erfcinv(0.5)", math.Erfcinv(0.5)},
		{"j0(2)", math.J0(2)},
		{"j1(2)", math.J1(2)},
		{"jn(3, 2)", math.Jn(3, 2)},
		{"y0(2)", math.Y0(2)},
		{"y1(2)", math.Y1(2)},
		{"yn(3, 2)", math.Yn(3, 2)},
	} {
		r, err := Eval(context.Background(), Request{Expr: c.expr, Digits: 17})
		if want := formatFloat(c.want, 17); err != nil || r.Text != want || r.Exact {
			t.Errorf("Eval(%q) = %s, exact %v, %v; want the float %s", c.expr, r.Text, r.Exact, err, want)
		}
	}
}

func TestFunctions_AnswerAndRefuseByTheirRules(t *testing.T) {
	checkRules(t, []rule{
		{
			name: "elementary",
			text: []textCase{
				{"abs(-3/4)", "0.75"},
				{"abs(-2.5 + sin(0))", "2.5"},
				{"sign(-7)", "-1"},
				{"sign(0)", "0"},
				{"sign(2.5 + sin(0))", "1"},
				{"sqrt(16)", "4"},
				{"sqrt(9/4)", "1.5"},
				{"sqrt(0)", "0"},
				{"pow(2, 10)", "1024"},
				{"pow(4, -1/2)", "0.5"},
				{"hypot(3, 4)", "5"},
				{"log(e)", "1"},
				{"log(8, 2)", "3"},
				{"log(1000, 10)", "3"},
				{"log10(1000)", "3"},
				{"log2(1024)", "10"},
				{"log10(10^400)", "400"},
				{"log(2^16000)", "11090.3548889591"},
				{"min(3, 1, 2)", "1"},
				{"max([3, 1, 2])", "3"},
				{"min(1/3, 0.3)", "0.3"},
				{"clamp(5, 0, 3)", "3"},
				{"clamp(-1, 0, 3)", "0"},
				{"clamp(2, 0, 3)", "2"},
				{"sqrt([1, 4, 9])", "[1, 2, 3]"},
				{"abs([-1, [2, -3]])", "[1, [2, 3]]"},
			},
			refuses: map[errCode][]string{
				codeDomain: {
					"log(0)", "log(2, 1)", "log1p(-1)", "log10(0)",
					"clamp(1, 3, 0)", "min([])",
				},
				codeType:    {`min("a", 1)`},
				codeDivZero: {"rem(1, 0)", "mod(1, 0)"},
			},
		},
		{
			name: "trigonometric",
			text: []textCase{{"cot([pi/4, -pi/4]) + tan([0, 0])", "[1, -1]"}},
			refuses: map[errCode][]string{
				codeDomain:  {"acos(-1.5)", "atanh(1)"},
				codeDivZero: {"csc(0)", "cot(0)"},
			},
		},
		{
			name: "special",
			text: []textCase{
				{"jn(0, [0, 0])", "[1, 1]"},
				{"beta(-0.5, 0.5)", "0"},
			},
			refuses: map[errCode][]string{
				codeDomain: {
					"gamma(0)", "gamma(-2)", "lgamma(-3)", "beta(0, 1)", "erfinv(1)", "erfcinv(0)",
					"y0(0)", "yn(2, -1)", "jn(1.5, 2)",
				},
				codeOverflow: {"gamma(200)"},
			},
		},
		{
			name: "integers",
			text: []textCase{
				{"factorial(0)", "1"},
				{"factorial(20)", "2432902008176640000"},
				{"25!", "15511210043330985984000000"},
				{"binomial(5, 2)", "10"},
				{"binomial(50, 25)", "126410606437752"},
				{"binomial(5, 7)", "0"},
				{"binomial(5, -1)", "0"},
				{"permutations(5, 2)", "20"},
				{"permutations(5, 0)", "1"},
				{"gcd(12, 18)", "6"},
				{"gcd(12, -18, 8)", "2"},
				{"gcd([0, 0])", "0"},
				{"lcm(4, 6)", "12"},
				{"lcm([2, 3, 4])", "12"},
				{"lcm(0, 5)", "0"},
				{"isprime(97)", "true"},
				{"isprime(1)", "false"},
				{"isprime(-7)", "false"},
				{"isprime(2^127 - 1)", "true"},
				{"isprime([2, 4, 5])", "[true, false, true]"},
				{"nextprime(1)", "2"},
				{"nextprime(2)", "3"},
				{"nextprime(13)", "17"},
				{"nextprime(2^64)", "18446744073709551629"},
				{"factor(360)", "[2, 2, 2, 3, 3, 5]"},
				{"factor(-12)", "[-1, 2, 2, 3]"},
				{"factor(1)", "[]"},
				{"factor(97)", "[97]"},
				// two 32-bit primes: Pollard's rho, not trial division
				{"factor(4294967291 * 4294967279)", "[4294967279, 4294967291]"},
				{"factor(2^64 - 1)", "[3, 5, 17, 257, 641, 65537, 6700417]"},
				{"divisors(12)", "[1, 2, 3, 4, 6, 12]"},
				{"divisors(1)", "[1]"},
				{"len(divisors(720720))", "240"},
				{"modpow(2, 10, 1000)", "24"},
				{"modpow(3, -1, 7)", "5"},
				{"modpow(2, 0, 1)", "0"},
				{"modinv(3, 7)", "5"},
				{"modinv(-3, 7)", "2"},
				{"fib(0)", "0"},
				{"fib(10)", "55"},
				{"fib(100)", "354224848179261915075"},
				{"fib(-8)", "-21"},
				{"fib(-7)", "13"},
			},
			hints: []failCase{
				{"factorial(2.5)", codeType, "integer"},
				{"factorial(sqrt(4) + sin(0))", codeType, "gamma"},
			},
			refuses: map[errCode][]string{
				codeDomain: {
					"factorial(-1)", "binomial(-1, 1)", "gcd([])", "factor(0)",
					"modpow(2, 3, 0)", "modpow(2, -1, 4)", "modinv(2, 4)", "modinv(2, 0)",
				},
				codeTooLarge: {
					"factor(2^64)", "modpow(2, 2^5000, 7)", "isprime(2^1024)", "fib(100000)",
					"binomial(10^6, 5*10^5)", "lcm(2^9000, 2^9000 - 1)",
				},
			},
		},
		{
			name: "bits and bases",
			text: []textCase{
				{"bitand(12, 10)", "8"},
				{"bitor(12, 10)", "14"},
				{"bitxor(12, 10)", "6"},
				{"bitnot(0)", "-1"},
				{"bitand(-1, 255)", "255"},
				{"shl(1, 10)", "1024"},
				{"shr(1024, 3)", "128"},
				{"shr(-5, 1)", "-3"},
				{"base(255, 16)", "ff"},
				{"base(-10, 2)", "-1010"},
				{"base([1, 2], 2)", `["1", "10"]`},
				{`frombase("ff", 16)`, "255"},
				{`frombase("FF", 16)`, "255"},
				{`frombase("z", 36)`, "35"},
				{`frombase(base(12345, 7), 7)`, "12345"},
			},
			refuses: map[errCode][]string{
				codeTooLarge: {"shl(1, 20000)"},
				codeDomain:   {"shl(1, -1)", "base(10, 1)", "base(10, 37)", `frombase("12", 2)`, `frombase("1_0", 2)`},
				codeType:     {"frombase(10, 2)", "bitand(1.5, 1)"},
			},
		},
		{
			name: "sequences",
			text: []textCase{
				{"len([1, 2, 3])", "3"},
				{"len([])", "0"},
				{"filter(1:10, x -> x % 2 == 0)", "[2, 4, 6, 8, 10]"},
				{"filter(x -> x > 1, [1, 2, 3])", "[2, 3]"},
				{"reduce(1:5, (a, b) -> a * b)", "120"},
				{"reduce(1:5, (a, b) -> a + b, 100)", "115"},
				{"reduce([], (a, b) -> a + b, 0)", "0"},
				{"sort([3, 1, 2])", "[1, 2, 3]"},
				{"sort([1/3, 0.3, -1])", "[-1, 0.3, 0.333333333333333]"},
				{`sort(["b", "a"])`, `["a", "b"]`},
				{"sort([[2, \"b\"], [1, \"a\"]], p -> p[1])", `[[1, "a"], [2, "b"]]`},
				{"sort([3, 1, 2], x -> -x)", "[3, 2, 1]"},
				{"reverse([1, 2, 3])", "[3, 2, 1]"},
				{"unique([1, 2, 1, 3, 2])", "[1, 2, 3]"},
				{"unique([0.5, 1/2, [1], [1]])", "[0.5, [1]]"},
				{"count([1, 2, 3])", "3"},
				{"count([1, 2, 3], x -> x > 1)", "2"},
				{"count([1, 2, 1], 1)", "2"},
				{"any([false, true])", "true"},
				{"any([])", "false"},
				{"all([true, true])", "true"},
				{"all([])", "true"},
				{"any(1:5, x -> x > 4)", "true"},
				{"all(1:5, x -> x > 4)", "false"},
				{"zip([1, 2, 3], [4, 5])", "[[1, 4], [2, 5]]"},
				{"sum([1, 2, 3])", "6"},
				{"sum(1, 2, 3)", "6"},
				{"sum([])", "0"},
				{"sum([[1, 2], [3, 4]])", "[4, 6]"},
				{"product([1, 2, 3, 4])", "24"},
				{"product([])", "1"},
				{"sum(1:100)", "5050"},
				{"sum(map(1:10, k -> 1/k))", "2.92896825396825"},
			},
			refuses: map[errCode][]string{
				codeType: {
					"map([1], 2)", "map(1, x -> x)", "filter([1], x -> x)", `sort([1, "a"])`, "any([1])",
					`sum(["a"])`, "len(1)", "unique([sin])",
				},
				codeDomain: {"reduce([], (a, b) -> a)"},
				codeArity:  {"map([1, 2], (a, b) -> a)"},
			},
		},
	})
}

func TestFunctions_RandomIsReproducibleWithASeed(t *testing.T) {
	seed := int64(42)
	expr := "[random(), randint(1, 6), randnormal(), shuffle(1:5), sample(1:10, 3)]"
	a, errA := Eval(context.Background(), Request{Expr: expr, Seed: &seed})
	b, errB := Eval(context.Background(), Request{Expr: expr, Seed: &seed})
	if errA != nil || errB != nil || a.Text != b.Text {
		t.Fatalf("seeded runs: %s (%v) and %s (%v), want the same", a.Text, errA, b.Text, errB)
	}
	for _, c := range []string{
		"r = random(); r >= 0 and r < 1",
		"all(map(1:200, i -> randint(-2, 2) >= -2 and randint(-2, 2) <= 2))",
		"sort(shuffle(1:20)) == 1:20",
		"s = sample(1:50, 50); sort(s) == 1:50",
		"len(unique(sample(1:100, 30))) == 30",
		"x = randnormal(10, 0); x == 10",
		"randint(2^70, 2^70) == 2^70",
	} {
		r, err := Eval(context.Background(), Request{Expr: c, Seed: &seed})
		if err != nil || r.Text != "true" {
			t.Errorf("%s = %q, %v", c, r.Text, err)
		}
	}
	if r := mustEval(t, "randint(1, 6)"); !r.Exact {
		t.Errorf("randint is not exact")
	}
	for expr, code := range map[string]errCode{
		"randint(5, 1)": codeDomain, "randint(0, 2^64)": codeTooLarge,
		"randnormal(0, -1)": codeDomain, "sample([1, 2], 3)": codeDomain,
	} {
		wantCode(t, expr, code)
	}
}

func TestFunctions_TableIsCompleteAndConsistent(t *testing.T) {
	fs := Functions()
	seen := map[string]bool{}
	for _, f := range fs {
		if seen[f.Name] {
			t.Errorf("%s listed twice", f.Name)
		}
		seen[f.Name] = true
		if f.Signature == "" || f.Summary == "" || f.Section == "" {
			t.Errorf("%s: missing signature, summary or section: %+v", f.Name, f)
		}
		if !strings.HasPrefix(f.Signature, f.Name+"(") {
			t.Errorf("%s: signature %q does not start with the name", f.Name, f.Signature)
		}
		b := builtinIndex[f.Name]
		if b == nil || b.fn == nil && f.Name != "if" {
			t.Errorf("%s: no implementation", f.Name)
		}
	}
	// The whole function list, by section: dropping or moving one is a change
	// callers see.
	want := map[string]string{
		SecElementary:    "abs sign sqrt cbrt exp expm1 log log10 log2 log1p pow hypot floor ceil round roundeven trunc mod rem min max clamp",
		SecTrig:          "sin cos tan asin acos atan atan2 sec csc cot sinh cosh tanh asinh acosh atanh deg rad",
		SecSpecial:       "gamma lgamma beta erf erfc erfinv erfcinv j0 j1 jn y0 y1 yn",
		SecIntegers:      "factorial binomial permutations gcd lcm isprime nextprime factor divisors modpow modinv fib",
		SecBits:          "bitand bitor bitxor bitnot shl shr base frombase",
		SecSequences:     "range map filter reduce sort reverse unique count any all zip sum product len",
		SecRandom:        "random randint randnormal shuffle sample",
		SecControl:       "if",
		SecDates:         "date datetime today now tz addmonths addyears eomonth datediff age yearfrac workdays addworkdays xnpv xirr year month day weekday isoweek dayofyear quarter daysinmonth isleap hour minute second datefmt",
		SecUnits:         "convert convertdelta units",
		SecStatistics:    "mean median mode spread geomean harmmean wmean variance stdev zscore quantile percentile rank cumsum cumprod diff covariance correlation linreg",
		SecFinance:       "pmt fv pv nper rate npv irr compound cagr pct pctchange",
		SecCalculus:      "integrate deriv root minimize polyfit polyval interp",
		SecDistributions: "normpdf normcdf norminv tpdf tcdf tinv chi2pdf chi2cdf chi2inv fpdf fcdf finv exppdf expcdf expinv unifpdf unifcdf unifinv binompdf binomcdf poisspdf poisscdf",
		SecMatrices:      "zeros ones identity diag reshape hstack vstack linspace transpose ctranspose size dot cross kron trace det matrank norm cond inv pinv solve lstsq lu qr cholesky eig svd",
		SecComplex:       "complex re im conj arg polyroots",
		SecTables:        "csv select where addcol head tail groupby pivot join leftjoin totals describe isempty",
	}
	got := map[string][]string{}
	for _, f := range fs {
		got[f.Section] = append(got[f.Section], f.Name)
	}
	if len(got) != len(want) {
		t.Errorf("sections = %v", got)
	}
	for sec, names := range want {
		w := strings.Fields(names)
		slices.Sort(w)
		if !slices.Equal(got[sec], w) { // Functions lists a section by name
			t.Errorf("section %s has %v, want %v", sec, got[sec], w)
		}
	}
}

func TestFunctions_ArityErrorsShowTheSignature(t *testing.T) {
	for _, f := range Functions() {
		b := builtinIndex[f.Name]
		if b.max < 0 || f.Name == "if" {
			continue
		}
		args := strings.TrimSuffix(strings.Repeat("1, ", b.max+1), ", ")
		e := mustFail(t, f.Name+"("+args+")", codeArity)
		if e.Hint != f.Signature {
			t.Errorf("%s: hint %q, want %q", f.Name, e.Hint, f.Signature)
		}
	}
}
