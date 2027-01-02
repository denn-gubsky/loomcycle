package main

import (
	"strings"
	"testing"
	"time"
)

func TestHist_QuantilesAreWithinTwoPercent(t *testing.T) {
	var h hist
	for i := 1; i <= 1000; i++ {
		h.add(time.Duration(i) * time.Millisecond)
	}
	for q, want := range map[float64]float64{.5: 500, .95: 950, .99: 990} {
		if got := ms(h.quantile(q)); got < want*.98 || got > want*1.03 {
			t.Errorf("p%.0f = %.1f ms, want about %.0f", q*100, got, want)
		}
	}
	if s := h.summary(); s.Max != 1000 || s.N != 1000 {
		t.Errorf("summary = %+v", s)
	}
	var empty hist
	empty.add(-time.Second)
	if empty.quantile(.99) != 0 {
		t.Errorf("a negative delay = %s, want 0", empty.quantile(.99))
	}
}

// The model answers after 100 ms and then every 50 ms. What the client sees
// later than that is the server's.
func TestAnswer_SeparatesTheServersDelayFromTheModels(t *testing.T) {
	at := time.Unix(1000, 0)
	a := answer{sent: at}
	var gaps []time.Duration
	gap := func(d time.Duration) { gaps = append(gaps, d) }
	a.feed("0:100000;1:500", at.Add(130*time.Millisecond), gap) // cut inside delta 1
	a.feed("00;", at.Add(190*time.Millisecond), gap)
	a.feed("2:100000;", at.Add(230*time.Millisecond), gap)
	if a.added != 30*time.Millisecond {
		t.Errorf("added to the first token = %s, want 30ms", a.added)
	}
	if len(gaps) != 2 || gaps[0] != 10*time.Millisecond || gaps[1] != -10*time.Millisecond {
		t.Errorf("added between tokens = %v, want 10ms and -10ms", gaps)
	}
	if wrong := a.finish(3); len(wrong) != 0 {
		t.Errorf("a whole answer: %v", wrong)
	}
}

func TestAnswer_ReportsLostRepeatedAndCutAnswers(t *testing.T) {
	for text, want := range map[string]string{
		"0:1;2:3;":     "delta 2 where 1 was due",
		"0:1;1:2;1:2;": "delta 1 where 2 was due",
		"0:1;1:2;":     "ended after delta 2 of 3",
		"0:1;x;":       "unreadable",
	} {
		a := answer{sent: time.Now()}
		a.feed(text, time.Now(), func(time.Duration) {})
		if got := strings.Join(a.finish(3), "; "); !strings.Contains(got, want) {
			t.Errorf("%q: %q, want it to say %q", text, got, want)
		}
	}
}

func TestJudge(t *testing.T) {
	o := options{maxTTFT: 250 * time.Millisecond, maxGap: 100 * time.Millisecond, idle: 2}
	good := report{measured: measured{Turns: 5, TTFT: summary{P95: 200}, Gap: summary{P99: 90}}, Idle: 2}
	if got := judge(o, good); len(got) != 0 {
		t.Errorf("a good run fails: %v", got)
	}
	bad := report{measured: measured{Turns: 5, TTFT: summary{P95: 300}, Gap: summary{P99: 101}, Broken: 1,
		Errors: map[string]int{"runs: 429": 3, "answer: cut": 1}},
		Idle: 1, Stalled: stalledReport{Unfinished: 1}, Outages: []outage{{}}}
	if got := judge(o, bad); len(got) != 7 {
		t.Errorf("a bad run gives %d failures, want 7: %v", len(got), got)
	}
	o.mayDie = 1
	if got := judge(o, bad); len(got) != 6 {
		t.Errorf("a run in which a replica may die gives %d failures, want 6: %v", len(got), got)
	}
	// By steps, the run is as good as each of them.
	steps := good
	steps.TTFT.P95 = 900
	steps.Steps = []stepReport{{Users: 10}, {Users: 20, Failures: []string{"slow"}}}
	if got := judge(o, steps); len(got) != 1 || got[0] != "at 20 users: slow" {
		t.Errorf("a run by steps: %v", got)
	}
	if got := judge(o, report{}); len(got) != 1 {
		t.Errorf("a run that measured nothing: %v", got)
	}
}

func TestSample_SumsTheReplicasGauges(t *testing.T) {
	var s sample
	for range 2 {
		s.addMetrics(strings.NewReader("# TYPE loomcycle_concurrency_active gauge\nloomcycle_concurrency_active{replica_id=\"a b\"} 3\nloomcycle_process_goroutines 1e+02\nother 9\n"))
	}
	if s.Active != 6 || s.Goroutines != 200 {
		t.Errorf("sample = %+v, want 6 active and 200 goroutines", s)
	}
}
