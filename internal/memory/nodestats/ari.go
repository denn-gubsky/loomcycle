package nodestats

// AdjustedRand is the adjusted Rand index of two labelings of the same items,
// item i labelled a[i] in one and b[i] in the other (labels are compared for
// equality only, so they need not match between the two): 1 for identical
// partitions, about 0 for chance agreement, negative for less than chance.
//
// ok is false when there is nothing to compare: fewer than two items, or a and b
// of different lengths. The index is undefined there (its expectation divides by
// the number of pairs, which is 0), and the caller reports no figure rather than
// a NaN.
func AdjustedRand(a, b []string) (float64, bool) {
	if len(a) != len(b) || len(a) < 2 {
		return 0, false
	}
	return adjustedRand(intLabels(a), intLabels(b)), true
}

// intLabels numbers string labels in order of first appearance.
func intLabels(ls []string) []int {
	ids := make(map[string]int, 8)
	out := make([]int, len(ls))
	for i, l := range ls {
		n, ok := ids[l]
		if !ok {
			n = len(ids)
			ids[l] = n
		}
		out[i] = n
	}
	return out
}
