//go:build race

package memory

// raceEnabled says the race detector is on: it slows the XML decoder about
// twentyfold, so the wall-time bounds in scheme_skos_cost_test.go do not apply.
const raceEnabled = true
