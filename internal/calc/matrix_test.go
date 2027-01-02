package calc

import (
	"strconv"
	"testing"
)

func TestMatrix_OperationsFollowTheirRules(t *testing.T) {
	checkRules(t, []rule{
		{
			name: "the product treats a vector on the right as a column, on the left as a row",
			exact: []textCase{
				{"[[1, 2], [3, 4]] * [[5, 6], [7, 8]]", "[[19, 22], [43, 50]]"},
				{"[[1, 2], [3, 4]] * [1, 1]", "[3, 7]"},
				{"[1, 1] * [[1, 2], [3, 4]]", "[4, 6]"},
				{"[[1, 2, 3]] * [[1], [2], [3]]", "[[14]]"},
				{"[[1], [2]] * [[3, 4]]", "[[3, 4], [6, 8]]"},
				// Scalars still broadcast over a matrix.
				{"2 * [[1, 2], [3, 4]]", "[[2, 4], [6, 8]]"},
				{"[[1, 2], [3, 4]] / 2", "[[0.5, 1], [1.5, 2]]"},
			},
			details: []failCase{ // both shapes are named
				{"[[1, 2, 3]] * [[1, 2]]", codeShape, "[1, 3]"},
				{"[[1, 2, 3]] * [[1, 2]]", codeShape, "[1, 2]"},
			},
			refuses: map[errCode][]string{codeShape: {"[[1, 2], [3, 4]] * [1, 2, 3]"}},
		},
		{
			name: "an exact product stays exact",
			exact: []textCase{
				{"[[1/2, 1/3]] * [3, 6]", "[3.5]"},
				{"[1/3, 1] * [[3, 0], [0, 1/7]]", "[1, 0.142857142857143]"},
				{"[[1, 2], [3, 4]]^5", "[[1069, 1558], [2337, 3406]]"},
				// F(100), past the 2^53 a float holds exactly.
				{"([[1, 1], [1, 0]]^99)[1, 1]", "354224848179261915075"},
				{"(ones(50, 50) * ones(50, 50))[1, 1]", "50"},
			},
			text: []textCase{
				{"[[1/2, 1/3], [1/4, 1/5]] * [[2, 3], [4, 5]] == [[7/3, 19/6], [13/10, 7/4]]", "true"},
				{"[[1/2, 0], [0, 1/3]]^4 == [[1/16, 0], [0, 1/81]]", "true"},
				// 2^16000 fits the exact cap and overflows a float.
				{"([[2^8000]] * [[2^8000]])[1, 1] == 2^16000", "true"},
			},
		},
		{
			name: "past a cap the product is computed in floats",
			float: []textCase{
				{"[[1, sqrt(2)]] * [[1], [0]]", "[[1]]"}, // a float operand
				// A side over 50.
				{"(ones(51, 2) * ones(2, 2))[1]", "[2, 2]"},
				{"ones(2, 51) * ones(51, 2)", "[[51, 51], [51, 51]]"},
				// A negative power goes through the float inverse.
				{"[[2, 0], [0, 4]]^-1", "[[0.5, 0], [0, 0.25]]"},
				// Elements of 4,001 bits: within the bit cap, over the cost cap.
				{"x = (2^2000 + 1) / 2^2000; A = map(1:50, i -> map(1:50, j -> x)); (A * A)[1, 1]", "50"},
				// A^k whose elements would pass the bit cap (A^k = A here).
				{"[[1/2, 1/2], [1/2, 1/2]]^5000", "[[0.5, 0.5], [0.5, 0.5]]"},
			},
			// Past the bit cap, the float path refuses what overflows a float.
			refuses: map[errCode][]string{codeOverflow: {"[[2^9000]] * [[2^9000]]"}},
		},
		{
			name: "element-wise operators need the same shape and name both",
			text: []textCase{
				{"[[1, 2], [3, 4]] + [[10, 20], [30, 40]]", "[[11, 22], [33, 44]]"},
				{"[[1, 2], [3, 4]] .* [[2, 2], [2, 2]]", "[[2, 4], [6, 8]]"},
				{"[[1, 2], [3, 4]] .^ 2", "[[1, 4], [9, 16]]"},
				{"[[4, 6]] ./ [[2, 3]]", "[[2, 2]]"},
			},
			details: []failCase{
				{"[[1, 2], [3, 4]] + [[1, 2, 3], [4, 5, 6]]", codeShape, "[2, 2]"},
				{"[[1, 2], [3, 4]] + [[1, 2, 3], [4, 5, 6]]", codeShape, "[2, 3]"},
			},
			// A matrix plus a vector is refused, not added row by row.
			refuses: map[errCode][]string{codeShape: {"[[1, 2], [3, 4]] + [1, 2]"}},
		},
		{
			name: "transpose and two-dimensional indexing",
			exact: []textCase{
				{"[[1, 2, 3], [4, 5, 6]]'", "[[1, 4], [2, 5], [3, 6]]"},
				{"A = [[1, 2], [3, 4]]; A''", "[[1, 2], [3, 4]]"},
				{"[1, 2, 3]'", "[[1, 2, 3]]"},
				{"transpose([[1, 2]])", "[[1], [2]]"},
				{"A = [[1, 2, 3], [4, 5, 6]]; A[2, 3]", "6"},
				{"A = [[1, 2, 3], [4, 5, 6]]; A[2, :]", "[4, 5, 6]"},
				{"A = [[1, 2, 3], [4, 5, 6]]; A[:, 2]", "[2, 5]"},
				{"A = [[1, 2, 3], [4, 5, 6]]; A[:, [1, 3]]", "[[1, 3], [4, 6]]"},
				{"A = [[1, 2, 3], [4, 5, 6]]; A[:, :]", "[[1, 2, 3], [4, 5, 6]]"},
				{"v = [10, 20, 30]; v[:]", "[10, 20, 30]"},
			},
			refuses: map[errCode][]string{
				codeIndex: {"A = [[1, 2], [3, 4]]; A[3, 1]", "A = [[1, 2], [3, 4]]; A[1, 0]"},
				codeType:  {"v = [1, 2]; v[1, 1]", "5'"},
			},
		},
		{
			name: "building functions keep exact values",
			exact: []textCase{
				{"zeros(2, 3)", "[[0, 0, 0], [0, 0, 0]]"},
				{"ones(3)", "[1, 1, 1]"},
				{"identity(3)", "[[1, 0, 0], [0, 1, 0], [0, 0, 1]]"},
				{"diag([1/3, 2])", "[[0.333333333333333, 0], [0, 2]]"},
				{"diag([[1, 2, 3], [4, 5, 6]])", "[1, 5]"},
				{"reshape([[1, 2], [3, 4]], 1, 4)", "[[1, 2, 3, 4]]"},
				{"hstack([[1, 2], [3, 4]], [5, 6])", "[[1, 2, 5], [3, 4, 6]]"},
				{"vstack([[1, 2]], [3, 4], [[5, 6]])", "[[1, 2], [3, 4], [5, 6]]"},
				{"linspace(1, 2, 4)", "[1, 1.33333333333333, 1.66666666666667, 2]"},
				{"linspace(5, 9, 1)", "[5]"},
				{"size(zeros(4, 2))", "[4, 2]"},
				{"size([1, 2, 3])", "[3]"},
				{"dot([1/2, 1/3], [2, 3])", "2"},
				{"cross([1, 2, 3], [4, 5, 6])", "[-3, 6, -3]"},
				{"kron([[1, 2]], [[1/3], [10]])", "[[0.333333333333333, 0.666666666666667], [10, 20]]"},
				{"trace([[1/2, 9], [9, 1/2]])", "1"},
			},
			refuses: map[errCode][]string{
				codeShape: {
					"reshape(1:6, 4, 2)", "hstack([[1], [2]], [[1]])", "vstack([1, 2], [1, 2, 3])",
					"cross([1, 2], [3, 4])", "dot([1, 2], [3])", "trace([[1, 2, 3]])", "det([[1, 2], [3]])",
				},
				codeDomain: {"zeros(0)"},
				codeType:   {"det([1, 2])"},
			},
		},
		{
			name: "integer powers of a square matrix",
			text: []textCase{
				// Fibonacci: [[1, 1], [1, 0]]^n holds F(n+1), F(n), F(n-1).
				{"[[1, 1], [1, 0]]^10", "[[89, 55], [55, 34]]"},
				{"[[1, 1], [1, 0]]^1", "[[1, 1], [1, 0]]"},
				{"[[2, 0], [0, 3]]^3", "[[8, 0], [0, 27]]"},
				// n = 0 is the identity, of the matrix's size.
				{"[[5, 6, 7], [1, 2, 3], [0, 0, 1]]^0", "[[1, 0, 0], [0, 1, 0], [0, 0, 1]]"},
				// A negative power is the inverse raised to |n|.
				{"round([[2, 0], [0, 4]]^-2, 12)", "[[0.25, 0], [0, 0.0625]]"},
				{"round([[1, 1], [0, 1]]^-3, 12)", "[[1, -3], [0, 1]]"},
				{"A = [[1, 2], [3, 4]]; A^3 == A * A * A", "true"},
				// An exponent written as a float that is a whole number counts.
				{"[[1, 1], [1, 0]]^2.0", "[[2, 1], [1, 1]]"},
			},
			hints: []failCase{
				{"[[1, 2], [3, 4]]^0.5", codeDomain, "fractional"},
				{"[[1, 2], [3, 4]]^0.5", codeDomain, ".^"},
			},
			details: []failCase{{"[[1, 2, 3], [4, 5, 6]]^2", codeShape, "2 × 3"}},
			refuses: map[errCode][]string{
				codeType: {
					"2^[[1, 2], [3, 4]]", "[[1, 2], [3, 4]]^[[1, 2], [3, 4]]", `[[1, 2], [3, 4]]^"2"`,
					"[[1, 2], [3, 4]]^(1 + 1i)", `[["a", 2], [3, 4]]^2`,
				},
				codeDomain: {"[[1, 2], [2, 4]]^-1"}, // singular: no negative power, as no inverse
				codeShape:  {"[[1, 2], [3]]^2"},
				// An exponent past 2^53 is not an integer a float can tell apart.
				codeTooLarge: {"[[1, 0], [0, 1]]^(2^60)"},
				// The float path overflows loudly, never returns Inf or NaN
				// (sqrt keeps it off the exact path).
				codeOverflow: {"[[1e200 * sqrt(2), 1e200], [1e200, 1e200]]^2", "[[1e10 * sqrt(2), 1], [1, 0.5]]^200"},
			},
		},
		{
			// By hand: (1+i)·1 + 2·i = 1+3i, (1+i)·i + 2·1 = 1+i, i·i = -1,
			// i·1 = i.
			name: "complex products and powers",
			text: []textCase{
				{"[[1 + 1i, 2], [0, 1i]] * [[1, 1i], [1i, 1]]", "[[1+3i, 1+1i], [-1+0i, 1i]]"},
				{"[[1i, 0], [0, 2]] * [1, 1i]", "[1i, 2i]"},
				{"[1i, 1] * [[1, 0], [0, 1]]", "[1i, 1+0i]"},
				{"[[1, 2]] * [[1i], [1i]]", "[[3i]]"},
				// The Pauli matrix Y squares to the identity.
				{"[[0, -1i], [1i, 0]]^2", "[[1+0i, 0i], [0i, 1+0i]]"},
				{"[[1i]]^3", "[[-1i]]"},
				{"[[1 + 1i, 2], [3, 4]]^0", "[[1, 0], [0, 1]]"},
				{"A = [[1 + 1i, 2], [3, 1i]]; A^3 == A * A * A", "true"},
				// ' stays the plain transpose; ctranspose also conjugates.
				{"[[1 + 2i, 3]]'", "[[1+2i], [3]]"},
				{"ctranspose([[1 + 2i, 3], [4i, 5]])", "[[1-2i, -4i], [3, 5]]"},
				{"ctranspose([1i, 2])", "[[-1i, 2]]"},
			},
			exact: []textCase{{"ctranspose([[1, 2], [3, 4]])", "[[1, 3], [2, 4]]"}},
			refuses: map[errCode][]string{
				codeShape:    {"[[1i, 2]] * [[1, 2]]", "[[1i, 2], [3]] * [[1], [2]]", "[[1i, 1]]^2"},
				codeType:     {`[[1i, "a"]] * [1, 2]`, "[[1i]] * []", "ctranspose(5)"},
				codeOverflow: {"[[1e308 + 1e308i, 1e308], [1, 1]]^2"},
			},
			hints: []failCase{ // the other routines are real
				{"inv([[1i]])", codeType, "element by element"},
				{"det([[1i, 0], [0, 1]])", codeType, "real"},
				{"solve([[1i]], [1])", codeType, "real"},
				{"eig([[1i]])", codeType, "real"},
				{"[[1i, 0], [0, 1]]^-1", codeType, "real"},
			},
		},
		{
			name: "norms, rank, determinant and decompositions of known matrices",
			text: []textCase{
				{"det([[4, 3], [6, 3]])", "-6"},
				{"matrank([[1, 2, 3], [2, 4, 6], [1, 0, 1]])", "2"},
				{"matrank(zeros(2, 2))", "0"},
				{"norm([3, 4])", "5"},
				{"norm([3, -4], 1)", "7"},
				{`norm([3, -4], "inf")`, "4"},
				{"norm([[1, 2], [3, 4]], 1)", "6"},
				{`norm([[1, 2], [3, 4]], "inf")`, "7"},
				{"norm([[3, 0], [0, 4]])", "5"},
				{"norm([[3, 0], [0, 4]], 2)", "4"},
				{"cond([[1, 0], [0, 4]])", "4"},
				{"eig([[2, 1], [1, 2]])[1]", "[1, 3]"},
				{"svd([[3, 0], [0, -4]])[2]", "[4, 3]"},
				{"lu([[0, 1], [1, 1]])[3]", "[[0, 1], [1, 0]]"},
				// The pseudo-inverse and least squares take a singular matrix.
				{"pinv([[1, 2], [2, 4]])", "[[0.04, 0.08], [0.08, 0.16]]"},
				// A tall matrix under the element cap is fine for least squares.
				{"x = linspace(0, 1, 2000); y = 3 * x + 1; round(lstsq(hstack(ones(2000), x), y), 9)", "[1, 3]"},
			},
			refuses: map[errCode][]string{
				codeDomain: {
					"inv([[1, 2], [2, 4]])", "solve([[1, 2], [2, 4]], [1, 2])", "cond([[1, 2], [2, 4]])",
					"cholesky([[1, 2], [2, 1]])", // symmetric, not positive definite
					"cholesky([[1, 2], [3, 4]])", // not symmetric
					`norm([1, 2], "max")`,
				},
				codeShape: {"inv([[1, 2, 3]])", "solve([[1, 2], [3, 4]], [1, 2, 3])", "qr([[1, 2, 3]])", "lu([[1, 2]])"},
			},
		},
		{
			name: "statistics of a matrix go column by column",
			text: []textCase{
				{"mean([[1, 10], [2, 20], [3, 60]])", "[2, 30]"},
				{"median([[1, 10], [2, 20], [9, 60]])", "[2, 20]"},
				{`variance([[2, 1], [4, 1], [4, 1], [4, 1], [5, 1], [5, 1], [7, 1], [9, 1]], "population")`, "[4, 0]"},
				{"stdev([[1, 5], [3, 5]])", "[1.4142135623731, 0]"},
				// Rows already add element by element, so sum is per column too.
				{"sum([[1, 10], [2, 20]])", "[3, 30]"},
			},
			refuses: map[errCode][]string{codeShape: {"mean([[1, 2], [3]])"}},
		},
	})
}

// Each expression is the size of an identity's error, zero up to rounding.
func TestMatrix_SolversAndDecompositionsSatisfyTheirIdentities(t *testing.T) {
	const a = "A = [[4, 1, 2], [1, 3, 0], [2, 0, 5]]; "   // symmetric positive definite
	const g = "G = [[2, -1, 0], [1, 1, 3], [0, 4, -2]]; " // general, invertible
	const tall = "T = [[1, 2, 3], [4, 5, 6], [7, 8, 10], [1, 0, 1]]; "
	for _, expr := range []string{
		g + "norm(inv(G) * G - identity(3))",
		g + "b = [1, 2, 3]; norm(solve(G, b) - inv(G) * b)",
		g + "b = [1, 2, 3]; norm(G * solve(G, b) - b)",
		g + "B = [[1, 0], [0, 1], [1, 1]]; norm(G * solve(G, B) - B)",
		g + "r = lu(G); norm(r[1] * r[2] - r[3] * G)",
		// Pivoting here is a 3-cycle, not its own inverse, so P versus P'
		// is told apart.
		"C = [[1, 2, 3], [4, 5, 6], [7, 8, 10]]; r = lu(C); norm(r[1] * r[2] - r[3] * C)",
		g + "r = lu(G); norm(r[1] - [[1, 0, 0], [r[1][2, 1], 1, 0], [r[1][3, 1], r[1][3, 2], 1]])",
		tall + "r = qr(T); norm(r[1] * r[2] - T)",
		tall + "r = qr(T); norm(r[1]' * r[1] - identity(4))",
		a + "L = cholesky(A); norm(L * L' - A)",
		a + "r = eig(A); V = r[2]; norm(A * V - V * diag(r[1]))",
		a + "r = eig(A); norm(r[2]' * r[2] - identity(3))",
		tall + "r = svd(T); norm(r[1] * diag(r[2]) * r[3]' - T)",
		tall + "norm(T * pinv(T) * T - T)",
		// The least-squares x satisfies the normal equations T'(Tx - b) = 0.
		tall + "b = [1, 2, 3, 4]; x = lstsq(T, b); norm(T' * (T * x - b))",
	} {
		r := mustEval(t, expr)
		if f, err := strconv.ParseFloat(r.Text, 64); err != nil || f > 1e-9 {
			t.Errorf("%s = %s, want under 1e-9", expr, r.Text)
		}
	}
}

func TestMatrixPower_ProductCount(t *testing.T) {
	for _, c := range []struct {
		k    uint64
		want int
	}{{1, 0}, {2, 1}, {3, 2}, {4, 2}, {5, 3}, {10, 4}, {1 << 20, 20}, {1<<20 + 1, 21}} {
		if got := powProducts(c.k); got != c.want {
			t.Errorf("powProducts(%d) = %d, want %d", c.k, got, c.want)
		}
	}
}

// A gonum panic is a refusal, never a crash.
func TestMatrix_GuardTurnsAPanicIntoARefusal(t *testing.T) {
	err := guard("the test", 3, func() *Error { panic("boom") })
	if err == nil || err.Code != string(codeDomain) || err.Pos != 3 {
		t.Fatalf("err = %v, want domain at 3", err)
	}
}
