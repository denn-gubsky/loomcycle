package memory

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// skosCostLimit is the wall time a 2 MiB adversarial file may take. The linear parse
// takes well under it; the quadratic one took seconds.
const skosCostLimit = 200 * time.Millisecond

// assertLinearParse checks that build(2 MiB) parses within skosCostLimit. Under the
// race detector (how CI runs the unit tests) the decoder alone takes seconds, so it
// checks the growth instead: 32 times the input may cost at most 100 times the time
// (linear is about 32, the quadratic parse about a thousand). The wide margin is for a
// shared CI machine, where one of the timings can stall.
//
// LOOMCYCLE_TEST_SKIP_TIMING=1 (set by CI on pull requests, where a shared runner's
// load decides a wall-clock verdict more than the code does) parses the file without
// timing it; the nightly run, which does not set it, checks the bound.
func assertLinearParse(t *testing.T, what string, build func(size int) []byte, scheme string) {
	t.Helper()
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "1" {
		timeParse(t, build(2<<20), scheme)
		t.Log("parse time not checked: LOOMCYCLE_TEST_SKIP_TIMING is set")
		return
	}
	if !raceEnabled {
		if d := timeParse(t, build(2<<20), scheme); d > skosCostLimit {
			t.Fatalf("a 2 MiB file %s took %v, want < %v", what, d, skosCostLimit)
		}
		return
	}
	small := timeParse(t, build(64<<10), scheme)
	large := timeParse(t, build(2<<20), scheme)
	t.Logf("64 KiB %v, 2 MiB %v (%.1fx)", small, large, float64(large)/float64(small))
	if large > 100*small {
		t.Fatalf("a file %s: 64 KiB took %v, 2 MiB took %v (%.1fx), want at most 100x",
			what, small, large, float64(large)/float64(small))
	}
}

// skosAdversarial builds a file of about size bytes in which one concept carries as
// many distinct references of one kind as fit — the shape that made ParseSKOS
// quadratic. ref formats one reference element for index i.
func skosAdversarial(size int, head string, ref func(i int) string) []byte {
	var b strings.Builder
	b.WriteString(`<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns:skos="http://www.w3.org/2004/02/skos/core#">`)
	b.WriteString(head)
	for i := 0; b.Len() < size; i++ {
		b.WriteString(ref(i))
	}
	b.WriteString(`</skos:Concept></rdf:RDF>`)
	return []byte(b.String())
}

// timeParse reports the fastest of three parses, so one scheduling hiccup on a shared
// machine does not fail the test.
func timeParse(t *testing.T, data []byte, scheme string) time.Duration {
	t.Helper()
	best := time.Duration(1<<63 - 1)
	for range 3 {
		start := time.Now()
		_, _, err := ParseSKOS(data, "en", scheme)
		d := time.Since(start)
		if err != nil && !strings.Contains(err.Error(), "over the limit") {
			t.Fatalf("ParseSKOS: %v", err)
		}
		if d < best {
			best = d
		}
	}
	return best
}

// TestParseSKOS_ManyBroaderRefsOnOneConceptParseInLinearTime: one concept naming tens
// of thousands of distinct broader concepts in a 2 MiB file is read in linear time
// (the per-concept list was deduplicated by a linear scan, 3 s of CPU per call).
func TestParseSKOS_ManyBroaderRefsOnOneConceptParseInLinearTime(t *testing.T) {
	assertLinearParse(t, "with one concept's broader references", func(size int) []byte {
		return skosAdversarial(size, `<skos:Concept rdf:about="http://x/c"><skos:prefLabel>C</skos:prefLabel>`,
			func(i int) string { return fmt.Sprintf(`<skos:broader rdf:resource="http://x/b%d"/>`, i) })
	}, "")
}

// TestParseSKOS_ManyNarrowerRefsToOneConceptParseInLinearTime: the same through
// narrower, where tens of thousands of concepts each name one child, so that child
// gathers as many parents. (The file is over the per-proposal concept limit and is
// refused, but only after the parent lists are built, which is the cost measured.)
func TestParseSKOS_ManyNarrowerRefsToOneConceptParseInLinearTime(t *testing.T) {
	assertLinearParse(t, "of concepts naming one narrower child", func(size int) []byte {
		var b strings.Builder
		b.WriteString(`<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns:skos="http://www.w3.org/2004/02/skos/core#">`)
		for i := 0; b.Len() < size; i++ {
			fmt.Fprintf(&b, `<skos:Concept rdf:about="http://x/p%d"><skos:narrower rdf:resource="http://x/k"/></skos:Concept>`, i)
		}
		b.WriteString(`</rdf:RDF>`)
		return []byte(b.String())
	}, "")
}

// TestParseSKOS_ManyTopConceptsOfAPickedSchemeParseInLinearTime: with several schemes,
// the members of the picked one are found without scanning its hasTopConcept list once
// per concept.
func TestParseSKOS_ManyTopConceptsOfAPickedSchemeParseInLinearTime(t *testing.T) {
	assertLinearParse(t, "with a long hasTopConcept list", func(size int) []byte {
		var b strings.Builder
		b.WriteString(`<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns:skos="http://www.w3.org/2004/02/skos/core#">`)
		b.WriteString(`<skos:ConceptScheme rdf:about="http://x/other"/>`)
		b.WriteString(`<skos:ConceptScheme rdf:about="http://x/s">`)
		// Half the file is the top list, half the concepts checked against it.
		for i := 0; b.Len() < size/2; i++ {
			fmt.Fprintf(&b, `<skos:hasTopConcept rdf:resource="http://x/t%d"/>`, i)
		}
		b.WriteString(`</skos:ConceptScheme>`)
		for i := 0; b.Len() < size; i++ {
			fmt.Fprintf(&b, `<skos:Concept rdf:about="http://x/c%d"/>`, i)
		}
		b.WriteString(`</rdf:RDF>`)
		return []byte(b.String())
	}, "http://x/s")
}
