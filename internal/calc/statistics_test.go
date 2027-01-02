package calc

import "testing"

// Data from the Wikipedia "Standard deviation" worked example: population
// sd of [2,4,4,4,5,5,7,9] is exactly 2, the sample variance 32/7.
const sdData = "[2, 4, 4, 4, 5, 5, 7, 9]"

// Data from the Excel docs for STDEV.S / STDEV.P / VAR.S / VAR.P (breaking
// strength of ten tools).
const excelSD = "[1345, 1301, 1368, 1322, 1310, 1370, 1318, 1350, 1303, 1299]"

func TestStatistics_AnswerAndRefuseByTheirRules(t *testing.T) {
	checkRules(t, []rule{
		{
			name: "exact input gives an exact result",
			exact: []textCase{
				{"mean([1, 2, 3, 4])", "2.5"},
				{"mean(1, 2)", "1.5"},
				{"mean([1/3, 1/6])", "0.25"},
				{"median([3, 1, 2])", "2"},
				{"median([4, 1, 3, 2])", "2.5"},
				{"median(1/3, 1/2)", "0.416666666666667"},
				{"mode([3, 3, 1, 2, 2])", "2"},
				{"mode([5])", "5"},
				{"spread([4, 9, 1])", "8"},
				{"variance(" + sdData + ")", "4.57142857142857"},
				{"variance(" + sdData + `, "population")`, "4"},
				{"stdev(" + sdData + `, "population")`, "2"},
				{"variance(" + excelSD + `)`, "754.266666666667"},
				{"variance(" + excelSD + `, "population")`, "678.84"},
				{"zscore(" + sdData + `, "population")`, "[-1.5, -0.5, -0.5, -0.5, 0, 0, 1, 2]"},
				{"harmmean([1, 2, 4])", "1.71428571428571"},
				// Excel docs COVARIANCE.S and COVARIANCE.P examples.
				{"covariance([2, 4, 8], [5, 11, 12])", "9.66666666666667"},
				{`covariance([3, 2, 4, 5, 6], [9, 7, 12, 15, 17], "population")`, "5.2"},
				// Excel docs SLOPE example: slope 0.305556 (11/36); intercept 19/6.
				{"linreg([1, 2, 3], [5, 7, 9])", "[2, 3]"},
				{"correlation([1, 2, 3], [2, 4, 6])", "1"},
				{"cumsum([1, 2, 3, 4])", "[1, 3, 6, 10]"},
				{"cumprod([1, 2, 3, 4])", "[1, 2, 6, 24]"},
				{"diff([1, 4, 9, 16])", "[3, 5, 7]"},
				{"rank([10, 20, 10, 30])", "[1.5, 3, 1.5, 4]"},
				{"rank([3, 3, 3])", "[2, 2, 2]"},
				// Excel docs HARMEAN example, exact here.
				{"round(harmmean([4, 5, 8, 7, 11, 4, 3]), 9)", "5.028375962"},
				{`variance([5], "population")`, "0"}, // defined, unlike the sample variance of one
			},
			text: []textCase{
				{"variance(" + sdData + ") == 32/7", "true"},
				{"harmmean([1, 2, 4]) == 12/7", "true"},
				{"wmean([1, 2, 3], [3, 2, 1]) == 5/3", "true"},
				{"linreg([6, 5, 11, 7, 5, 4, 4], [2, 3, 9, 1, 8, 7, 5]) == [11/36, 19/6]", "true"},
				{"cumsum([])", "[]"},
				{"diff([7])", "[]"},
				{"quantile([4, 1, 3, 2], 0.5) == median([4, 1, 3, 2])", "true"},
			},
		},
		{
			name: "a root or a float in the input gives a float",
			float: []textCase{
				{"stdev(" + sdData + ")", "2.1380899352994"},
				// Excel docs: STDEV.S = 27.46391572, STDEV.P = 26.05455814.
				{"round(stdev(" + excelSD + "), 8)", "27.46391572"},
				{"round(stdev(" + excelSD + `, "population"), 8)`, "26.05455814"},
				// Excel docs GEOMEAN example: 5.476986969 (shown cut, not rounded:
				// the value is 5.4769869696...).
				{"round(geomean([4, 5, 8, 7, 11, 4, 3]), 8)", "5.47698697"},
				{"geomean(2, 8)", "4"},
				// Excel docs CORREL example: 0.997054486.
				{"round(correlation([3, 2, 4, 5, 6], [9, 7, 12, 15, 17]), 9)", "0.997054486"},
				{"mean([1, 2.5 + sin(0)])", "1.75"},
			},
		},
		{
			// The linear-interpolation method: numpy's default, Excel's
			// PERCENTILE.INC, R type 7. Excel docs: PERCENTILE.INC({1,2,3,4}, 0.3) =
			// 1.9.
			name: "quantile interpolates linearly",
			exact: []textCase{
				{"quantile([1, 2, 3, 4], 0.3)", "1.9"},
				{"percentile([1, 2, 3, 4], 30)", "1.9"},
				{"quantile([1, 2, 3, 4], 0.25)", "1.75"},
				{"quantile([4, 1, 3, 2], 0)", "1"},
				{"quantile([4, 1, 3, 2], 1)", "4"},
				{"quantile([7], 0.9)", "7"},
				{"percentile([10, 20, 30, 40, 50], 90)", "46"},
				{"quantile([1, 2, 3], 1/3)", "1.66666666666667"},
			},
			refuses: map[errCode][]string{codeDomain: {"quantile([1, 2], 1.5)", "quantile([1, 2], -0.1)", "percentile([1, 2], 101)"}},
		},
		{
			// percentile(v, 0.9) is the 0.9th percentile, not the 90th: in the Calc
			// help measurement models passed a 0–1 level to percentile and got a quiet
			// wrong answer. A level strictly between 0 and 1 is refused with the two
			// calls that do mean it; 0 and 1 stay valid (the minimum, and the 1st
			// percentile, a figure people do ask for). quantile above 1 names the
			// reverse slip.
			name: "percentile refuses a 0 to 1 level",
			exact: []textCase{
				{"percentile([10, 20, 30, 40, 50], 0)", "10"},
				{"percentile([10, 20, 30, 40, 50], 1)", "10.4"},
				{"percentile([10, 20, 30, 40, 50], 1.5)", "10.6"},
				{"percentile([10, 20, 30, 40, 50], 100)", "50"},
			},
			hints: []failCase{
				{"percentile([1, 2, 3], 0.9)", codeDomain, "percentile(v, 90)"},
				{"percentile([1, 2, 3], 0.9)", codeDomain, "quantile(v, 0.9)"},
				{"percentile([1, 2, 3], 0.01)", codeDomain, "percentile(v, 90)"},
				{"percentile([1, 2, 3], 1/3)", codeDomain, "percentile(v, 90)"},
				{"quantile([1, 2, 3], 90)", codeDomain, "quantile(v, 0.9)"},
				{"quantile([1, 2, 3], 90)", codeDomain, "percentile(v, 90)"},
			},
		},
		{
			name: "empty, mismatched and degenerate input is refused",
			refuses: map[errCode][]string{
				codeDomain: {
					"mean([])", "median([])", "mode([])", "spread([])", "geomean([])", "harmmean([])",
					"variance([])", "stdev([])", "quantile([], 0.5)", "wmean([], [])",
					"variance([5])",                        // a sample of one
					"geomean([2, 0])", "harmmean([-1, 2])", // non-positive
					"zscore([3, 3, 3])",           // zero deviation
					"correlation([1, 1], [2, 3])", // x does not vary
					"linreg([2, 2], [1, 5])",      // vertical line
					"linreg([1], [1])",            // one point
					"wmean([1, 2], [1, -1])",      // weights sum to zero
					`variance([1, 2], "pop")`,     // unknown kind
				},
				codeShape: {"covariance([1, 2, 3], [1, 2])", "correlation([1, 2], [1])", "linreg([1, 2, 3], [4, 5])", "wmean([1, 2], [1])"},
				codeType:  {`mean(["a"])`, "mean([1, [2]])", "cumsum(5)", `variance([1, 2], 0)`, `median(1, "x")`},
			},
		},
	})
}
