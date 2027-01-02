package main

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// measure gathers what the users' turns came to, over the whole run or over one
// step of it.
type measure struct {
	ttft, noWait, docTTFT, gap, wait hist

	mu      sync.Mutex
	turns   int64
	queued  int64
	broken  int
	lost    int
	byAgent map[string]int
	errs    map[string]int
}

func newMeasure() *measure {
	return &measure{byAgent: map[string]int{}, errs: map[string]int{}}
}

// measured is a measure's part of the report.
type measured struct {
	Turns   int64          `json:"turns"`
	ByAgent map[string]int `json:"turns_by_agent"`
	Queued  int64          `json:"turns_queued"`
	// Chats only. A document turn writes first, and a fan-out waits for its
	// children's answers, which is the model's time.
	TTFT    summary `json:"added_to_first_token"`
	DocTTFT summary `json:"added_to_first_token_after_a_document_write"`
	NoWait  summary `json:"added_to_first_token_without_queue_wait"`
	Gap     summary `json:"added_between_tokens"`
	Wait    summary `json:"queue_wait"`
	Broken  int     `json:"answers_broken"`
	// Lost turns ended with their replica. They are no failure of the others.
	Lost   int            `json:"turns_lost_with_a_replica"`
	Errors map[string]int `json:"errors"`
}

func (m *measure) fail(err error) {
	msg := err.Error()
	if len(msg) > 200 {
		msg = msg[:200]
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.errs) >= 100 && m.errs[msg] == 0 {
		msg = "other errors"
	}
	m.errs[msg]++
}

func (m *measure) turn(agent string, t *turnResult, want int) {
	switch {
	case t.answer.next == 0:
	case agent == "load-chat":
		m.ttft.add(t.answer.added)
		m.noWait.add(t.answer.added - t.queueWait)
	case agent == "load-docwrite":
		m.docTTFT.add(t.answer.added)
	}
	if t.queued {
		m.wait.add(t.queueWait)
	}
	wrong := t.answer.finish(want)
	m.mu.Lock()
	m.turns++
	if t.queued {
		m.queued++
	}
	m.byAgent[agent]++
	if len(wrong) > 0 {
		m.broken++
	}
	m.mu.Unlock()
	if len(wrong) > 0 {
		m.fail(fmt.Errorf("answer: %s", wrong[0]))
	}
}

func (m *measure) addLost() {
	m.mu.Lock()
	m.lost++
	m.mu.Unlock()
}

func (m *measure) report() measured {
	r := measured{TTFT: m.ttft.summary(), NoWait: m.noWait.summary(), DocTTFT: m.docTTFT.summary(), Gap: m.gap.summary(), Wait: m.wait.summary(),
		ByAgent: map[string]int{}, Errors: map[string]int{}}
	m.mu.Lock()
	defer m.mu.Unlock()
	r.Turns, r.Queued, r.Broken, r.Lost = m.turns, m.queued, m.broken, m.lost
	// Copies: users still at work write to these.
	for k, v := range m.byAgent {
		r.ByAgent[k] = v
	}
	for k, v := range m.errs {
		r.Errors[k] = v
	}
	return r
}

// judge holds what was measured to the criteria that are about the turns.
func (r measured) judge(o options) []string {
	if r.Turns == 0 {
		return []string{"no turn ended: nothing was measured"}
	}
	var out []string
	if d := time.Duration(r.TTFT.P95 * float64(time.Millisecond)); d > o.maxTTFT {
		out = append(out, fmt.Sprintf("time added to the first token, p95: %.0f ms, over %s", r.TTFT.P95, o.maxTTFT))
	}
	if d := time.Duration(r.Gap.P99 * float64(time.Millisecond)); d > o.maxGap {
		out = append(out, fmt.Sprintf("time added between tokens, p99: %.0f ms, over %s", r.Gap.P99, o.maxGap))
	}
	if r.Broken > 0 {
		out = append(out, fmt.Sprintf("%d answers with missing or repeated tokens", r.Broken))
	}
	failed := 0
	for msg, n := range r.Errors {
		if !strings.HasPrefix(msg, "answer: ") {
			failed += n
		}
	}
	if failed > 0 {
		out = append(out, fmt.Sprintf("%d requests failed", failed))
	}
	return out
}

// tenantReport is how long the turns of one tenant waited for a slot. A turn
// that did not queue waited 0.
type tenantReport struct {
	Tenant string  `json:"tenant"`
	Users  int     `json:"users"`
	Wait   summary `json:"wait"`
}

// unfairWait is below what fairness is judged at: a wait nobody notices.
const unfairWait = 100 * time.Millisecond

// judgeTenants holds the smallest tenant at work to the fleet: its median wait
// may be twice the median of all turns.
func judgeTenants(tenants []tenantReport, all summary) []string {
	if len(tenants) < 2 {
		return nil
	}
	small := tenants[0]
	for _, t := range tenants[1:] {
		if t.Users <= small.Users {
			small = t
		}
	}
	if small.Wait.P50 > 2*all.P50 && small.Wait.P50 > ms(unfairWait) {
		return []string{fmt.Sprintf("the smallest tenant's turns wait %.0f ms at the median, over twice the %.0f ms of all turns", small.Wait.P50, all.P50)}
	}
	return nil
}
