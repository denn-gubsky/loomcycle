package calc

import "testing"

// The integrals, derivatives, roots and minima have closed forms (any
// calculus text; the Gaussian integral sqrt(pi) and the Dottie number
// 0.739085133215161, the root of cos(x) = x, as tabulated in Abramowitz
// and Stegun and OEIS A003957). Each float is compared after round(x, k)
// at the digits the method promises, never at its last digit: Go fuses
// multiply-adds on arm64 and not on amd64, so the last digit differs
// between platforms. Only results that are exact by construction (an
// empty interval, an end of the interval, a kink's two equal slopes) are
// compared unrounded.
func TestCalculus_MatchesClosedForms(t *testing.T) {
	checkRules(t, []rule{
		{
			name: "integrals",
			float: []textCase{
				{"round(integrate(x -> x^2, 0, 3), 10)", "9"},
				{"round(integrate(sin, 0, pi), 10)", "2"},
				{"round(integrate(x -> 4 / (1 + x^2), 0, 1), 10)", "3.1415926536"},
				{"round(integrate(x -> x, 1, 0), 10)", "-0.5"}, // reversed bounds change the sign
				{"integrate(x -> x, 2, 2)", "0"},
				{"round(integrate(sin, -1, 1), 10)", "0"},                // cancels: the floor relative to |f| converges
				{"round(integrate(x -> 1 / sqrt(x), 0, 1), 8)", "2"},     // integrable singularity at an end
				{"round(integrate(x -> x^2 * exp(-x), 0, 50), 10)", "2"}, // gamma(3)
				{"round(integrate(x -> sin(100 * x)^2, 0, pi), 9)", "1.570796327"},
				{"f(t) = t^3 - t; round(integrate(f, 0, 2), 10)", "2"},
				{"g = x -> 1; round(integrate(g, 0, 5), 10)", "5"},
			},
			text: []textCase{
				{"round(integrate(x -> exp(-x^2), -10, 10), 10) == round(sqrt(pi), 10)", "true"},
			},
		},
		{
			name: "derivatives",
			float: []textCase{
				{"round(deriv(x -> x^3, 2), 9)", "12"},
				{"round(deriv(sin, 0), 9)", "1"},
				{"round(deriv(log, 10), 9)", "0.1"},
				{"round(deriv(sqrt, 0.001), 7)", "15.8113883"}, // 1 / (2 sqrt(0.001)); the step scales with x
				{"round(deriv(x -> x^2, 1e6), 3)", "2000000"},
				{"deriv(abs, 0)", "0"}, // the symmetric derivative: at a kink, the mean of the two slopes
			},
			text: []textCase{
				{"round(deriv(exp, 1), 9) == round(e, 9)", "true"},
			},
		},
		{
			name: "roots and minima",
			float: []textCase{
				{"round(root(x -> x^2 - 2, 0, 2), 10)", "1.4142135624"},
				{"round(root(cos, 0, 3), 10)", "1.5707963268"},
				{"round(root(x -> cos(x) - x, 0, 1), 10)", "0.7390851332"},
				{"round(root(x -> exp(x) - 10^6, 0, 100), 10)", "13.815510558"}, // ln(10^6)
				{"root(x -> x - 1, 1, 3)", "1"},                                 // a root at an end
				// A minimum's position is good to about 8 digits.
				{"round(minimize(x -> (x - 2)^2 + 1, 0, 5), 6)", "2"},
				{"round(minimize(cos, 0, 2 * pi), 6)", "3.141593"},
				{"round(minimize(x -> 1 / x + x, 0, 5), 6)", "1"}, // the end where f is undefined is never evaluated
				{"round(minimize(x -> x^4 - 3 * x^3 + 2, 0, 4), 6)", "2.25"},
				{"minimize(x -> x, 0, 1)", "0"}, // a minimum at an end is returned exactly
				{"minimize(x -> -x, 0, 1)", "1"},
			},
		},
		{
			name: "what has no answer is refused",
			refuses: map[errCode][]string{
				codeNoConvergence: {
					"integrate(x -> 1 / x, 0, 1)",    // not integrable
					"deriv(x -> if(x > 0, 1, 0), 0)", // a jump
					"deriv(x -> sin(1 / x), 0.001)",  // too rough at this scale
				},
				codeDomain: {
					"root(x -> x^2 + 1, -1, 1)",                    // no sign change
					"root(x -> x, 2, 1)", "minimize(x -> x, 1, 1)", // a not below b
				},
				codeType:     {"integrate(5, 0, 1)", "integrate(x -> [x], 0, 1)", `root(x -> "a", 0, 1)`, "deriv(sin, [1])"},
				codeArity:    {"integrate((x, y) -> x, 0, 1)"},
				codeOverflow: {"deriv(x -> 1, 1.7e308)"},      // x ± h past the float range never reaches f as an infinity
				codeDivZero:  {"minimize(x -> -1 / x, 0, 1)"}, // an error inside f is f's own, not a convergence failure
			},
		},
		{
			// NumPy docs examples: numpy.polyfit's cubic fit, numpy.polyval and
			// numpy.interp; a degree-1 fit is linreg's line ([1.99, 0.05], exact there).
			name: "polynomials and interpolation match NumPy",
			exact: []textCase{
				{"polyval([3, 0, 1], 5)", "76"},
				{"polyval([1, 2, 3], [0, 1, 2])", "[3, 6, 11]"},
				{"interp([1, 1.5, 2.72], [1, 2, 3], [3, 2, 0])", "[3, 2.5, 0.56]"},
				{"interp(2.5, [1, 2, 3], [10, 20, 40])", "30"},
				{"interp(3, [1, 2, 3], [10, 20, 40])", "40"},
			},
			float: []textCase{
				{"round(polyfit([0, 1, 2, 3, 4, 5], [0, 0.8, 0.9, 0.1, -0.8, -1], 3), 8)", "[0.08703704, -0.81349206, 1.69312169, -0.03968254]"},
				{"round(polyfit([0, 1, 2, 3], [1, 3, 7, 13], 2), 10)", "[1, 1, 1]"},
				{"round(polyfit(1:5, [2.1, 3.9, 6.2, 7.8, 10.1], 1), 12)", "[1.99, 0.05]"},
			},
			text: []textCase{
				{"polyval([1/2, 1/3], 1/5) == 13/30", "true"},
				{"interp(1/3, [0, 1], [0, 1/7]) == 1/21", "true"},
			},
			refuses: map[errCode][]string{
				codeDomain: {
					"polyfit([1, 1, 1], [1, 2, 3], 1)", // one distinct x for a line
					"polyfit([1, 2], [1, 2], 2)", "polyfit([1, 2], [1, 2], -1)", "polyfit([1, 2], [1, 2], 0.5)",
					"polyval([], 2)",
					"interp(0, [1, 2], [1, 2])", "interp(3, [1, 2], [1, 2])", // outside the table
					"interp(1, [2, 1], [1, 2])", "interp(1, [1, 1], [1, 2])", "interp(1, [1], [1])",
				},
				codeType:  {`interp("a", [1, 2], [1, 2])`, `polyval([1], ["a"])`},
				codeShape: {"polyfit([1, 2, 3], [1, 2], 1)", "interp(1, [1, 2], [1])"},
			},
		},
	})
}

// counter is a built-in f that counts its evaluations and charges no steps
// of its own, so a test sees exactly what the method charges.
func counter(n *int, f func(float64) float64) *fnVal {
	return &fnVal{name: "f", builtin: &builtin{name: "f", min: 1, max: 1,
		fn: func(_ *evaluator, a args) (val, *Error) {
			*n++
			return floatNum(f(a.v[0].(num).float())), nil
		}}}
}

// Every evaluation of f costs the call's step plus one for the method's own
// arithmetic, so the step bound limits the methods' work as well as f's.
func TestCalculus_EveryEvaluationIsCharged(t *testing.T) {
	cases := []struct {
		name string
		fn   func(*evaluator, args) (val, *Error)
		f    func(float64) float64
		rest []val
	}{
		{"integrate", fnIntegrate, func(x float64) float64 { return 1 / (x*x + 1e-4) }, []val{floatNum(-1), floatNum(1)}},
		{"deriv", fnDeriv, func(x float64) float64 { return x * x * x }, []val{floatNum(2)}},
		{"root", fnRoot, func(x float64) float64 { return x*x - 2 }, []val{floatNum(0), floatNum(2)}},
		{"minimize", fnMinimize, func(x float64) float64 { return (x - 1) * (x - 1) }, []val{floatNum(0), floatNum(3)}},
	}
	for _, c := range cases {
		n := 0
		e := newTestEvaluator()
		argv := append([]val{counter(&n, c.f)}, c.rest...)
		if _, err := c.fn(e, args{v: argv, name: c.name}); err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if n < 5 || e.steps < 2*n {
			t.Errorf("%s evaluated f %d times and charged %d steps, want at least %d", c.name, n, e.steps, 2*n)
		}
	}
}

// A method that does not converge stops at its cap and is refused, never
// answered with its last estimate, and never runs past the cap.
func TestCalculus_EvaluationCapsStopMethodsThatDoNotConverge(t *testing.T) {
	cases := []struct {
		name  string
		fn    func(*evaluator, args) (val, *Error)
		f     func(float64) float64
		rest  []val
		limit int
	}{
		{"integrate", fnIntegrate, func(x float64) float64 { return 1 / x }, []val{floatNum(0), floatNum(1)}, maxIntegrateEvals},
		{"deriv", fnDeriv, func(x float64) float64 {
			if x > 0 {
				return 1
			}
			return 0
		}, []val{floatNum(0)}, maxDerivEvals},
	}
	for _, c := range cases {
		n := 0
		e := newTestEvaluator()
		argv := append([]val{counter(&n, c.f)}, c.rest...)
		_, err := c.fn(e, args{v: argv, name: c.name})
		if !hasCode(err, codeNoConvergence) {
			t.Errorf("%s: err = %v, want no_convergence", c.name, err)
		}
		if n > c.limit {
			t.Errorf("%s evaluated f %d times, over its cap of %d", c.name, n, c.limit)
		}
	}
	// The cap itself: the evaluation past it is refused before f runs.
	n := 0
	e := newTestEvaluator()
	p := &probe{e: e, f: counter(&n, func(x float64) float64 { return x }), a: args{name: "t"}, limit: 3}
	for i := range 4 {
		_, err := p.at(1)
		if i < 3 && err != nil || i == 3 && (err == nil || err.Code != string(codeNoConvergence)) {
			t.Errorf("evaluation %d: err = %v", i+1, err)
		}
	}
	if n != 3 {
		t.Errorf("f ran %d times under a cap of 3", n)
	}
}
