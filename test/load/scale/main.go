// Command scale drives a loomcycle deployment with the load RFC JM names and
// reports what the runtime added to the model's own time. The model is the mock
// provider's streaming one, so a run costs nothing. See README.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type options struct {
	bases    []string
	token    string
	runs     int
	duration time.Duration
	ramp     time.Duration
	fanout   int
	docs     int
	idle     int
	stalled  int
	tokens   int
	pgDSN    string
	out      string
	sample   time.Duration
	turnMax  time.Duration
	maxTTFT  time.Duration
	maxGap   time.Duration
	seedDocs int
	fleet
}

func parseFlags() options {
	var o options
	var bases string
	flag.StringVar(&bases, "base-url", "http://127.0.0.1:8787", "replicas, comma-separated; users are spread over them")
	flag.StringVar(&o.token, "token", os.Getenv("LOOMCYCLE_AUTH_TOKEN"), "bearer (default $LOOMCYCLE_AUTH_TOKEN)")
	flag.IntVar(&o.runs, "runs", 50, "users working at once, each with one turn in progress")
	flag.DurationVar(&o.duration, "duration", 2*time.Minute, "how long to start new turns")
	flag.DurationVar(&o.ramp, "ramp", 10*time.Second, "time over which the users arrive")
	flag.IntVar(&o.fanout, "fanout", 10, "percent of turns that start three sub-agents")
	flag.IntVar(&o.docs, "docs", 10, "percent of turns that write a document")
	flag.IntVar(&o.idle, "idle", 0, "idle interactive chats held open")
	flag.IntVar(&o.stalled, "stalled", 0, "clients that stop reading their answer")
	flag.IntVar(&o.tokens, "tokens", 500, "deltas in an answer; must match the server's LOOMCYCLE_MOCK_STREAM_TOKENS")
	flag.StringVar(&o.pgDSN, "pg-dsn", os.Getenv("LOOMCYCLE_PG_DSN"), "the store's Postgres, to report its commits, WAL and connections (default $LOOMCYCLE_PG_DSN)")
	flag.StringVar(&o.out, "out", "", "directory for report.json (default results/<time>)")
	flag.DurationVar(&o.sample, "sample", 5*time.Second, "how often to read /metrics and Postgres")
	flag.DurationVar(&o.turnMax, "turn-timeout", 3*time.Minute, "a turn that takes longer has failed; a frozen server then ends the test instead of holding it")
	flag.DurationVar(&o.maxTTFT, "max-ttft-p95", 250*time.Millisecond, "pass: time added to the first token, 95th percentile")
	flag.DurationVar(&o.maxGap, "max-gap-p99", 100*time.Millisecond, "pass: time added between tokens, 99th percentile")
	flag.IntVar(&o.seedDocs, "seed-documents", 0, "write a document for each of this many of the seeded users, and do nothing else; needs an admin's bearer")
	flag.IntVar(&o.users, "users", 10000, "with --seed-documents: the seeder's --users")
	flag.IntVar(&o.tenants, "tenants", 20, "with --seed-documents: the seeder's --tenants")
	flag.Parse()
	for _, b := range strings.Split(bases, ",") {
		if b = strings.TrimRight(strings.TrimSpace(b), "/"); b != "" {
			o.bases = append(o.bases, b)
		}
	}
	if len(o.bases) == 0 || o.token == "" || o.runs < 1 || o.fanout < 0 || o.docs < 0 || o.fanout+o.docs > 100 || o.sample <= 0 {
		fmt.Fprintln(os.Stderr, "scale: needs --base-url, --token, --runs >= 1, --sample > 0, and --fanout + --docs within 100")
		os.Exit(2)
	}
	if err := o.check(); o.seedDocs > 0 && (err != nil || o.seedDocs > o.users) {
		fmt.Fprintf(os.Stderr, "scale: --seed-documents must be within --users (%v)\n", err)
		os.Exit(2)
	}
	if o.out == "" {
		o.out = filepath.Join("results", time.Now().UTC().Format("20060102T150405Z"))
	}
	return o
}

type report struct {
	Started time.Time      `json:"started"`
	Seconds float64        `json:"seconds"`
	Options map[string]any `json:"options"`
	Turns   int64          `json:"turns"`
	ByAgent map[string]int `json:"turns_by_agent"`
	Queued  int64          `json:"turns_queued"`
	// Chats only. A document turn writes first, and a fan-out waits for its
	// children's answers, which is the model's time.
	TTFT     summary        `json:"added_to_first_token"`
	DocTTFT  summary        `json:"added_to_first_token_after_a_document_write"`
	NoWait   summary        `json:"added_to_first_token_without_queue_wait"`
	Gap      summary        `json:"added_between_tokens"`
	Wait     summary        `json:"queue_wait"`
	Broken   int            `json:"answers_broken"`
	Errors   map[string]int `json:"errors"`
	Idle     int64          `json:"idle_chats_parked"`
	Stalled  stalledReport  `json:"stalled_clients"`
	Samples  []sample       `json:"samples"`
	Failures []string       `json:"failures"`
}

type load struct {
	o      options
	client *client

	ttft, noWait, docTTFT, gap, wait hist
	turns, queued, parked            atomic.Int64

	mu      sync.Mutex
	broken  int
	byAgent map[string]int
	errs    map[string]int
}

func (l *load) fail(err error) {
	msg := err.Error()
	if len(msg) > 200 {
		msg = msg[:200]
	}
	l.mu.Lock()
	l.errs[msg]++
	l.mu.Unlock()
}

// user works through turns until stop is done, and then ends the one it is in.
func (l *load) user(ctx context.Context, stop <-chan struct{}, n int) {
	base := l.o.bases[n%len(l.o.bases)]
	sessions := map[string]string{} // a chat for each agent, continued at each turn
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		default:
		}
		agent := "load-chat"
		if r := rand.IntN(100); r < l.o.fanout {
			agent = "load-fanout"
		} else if r < l.o.fanout+l.o.docs {
			agent = "load-docwrite"
		}
		tctx, done := context.WithTimeout(ctx, l.o.turnMax)
		t, err := l.client.turn(tctx, base, agent, fmt.Sprintf("load-user-%d", n), sessions[agent], func(d time.Duration) { l.gap.add(d) })
		timedOut := tctx.Err() != nil
		done()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if timedOut {
				err = fmt.Errorf("a turn did not end within %s", l.o.turnMax)
			}
			l.fail(err)
			// A refused start must not become a busy loop.
			time.Sleep(time.Second)
			continue
		}
		sessions[agent] = t.session
		l.turns.Add(1)
		switch {
		case t.answer.next == 0:
		case agent == "load-chat":
			l.ttft.add(t.answer.added)
			l.noWait.add(t.answer.added - t.queueWait)
		case agent == "load-docwrite":
			l.docTTFT.add(t.answer.added)
		}
		if t.queued {
			l.queued.Add(1)
			l.wait.add(t.queueWait)
		}
		wrong := t.answer.finish(l.o.tokens)
		l.mu.Lock()
		l.byAgent[agent]++
		if len(wrong) > 0 {
			l.broken++
			if len(l.errs) < 100 {
				l.errs["answer: "+wrong[0]]++
			}
		}
		l.mu.Unlock()
	}
}

// arrive starts n workers spread over the ramp.
func (l *load) arrive(ctx context.Context, wg *sync.WaitGroup, n int, work func(i int)) {
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-time.After(l.o.ramp * time.Duration(i) / time.Duration(n)):
				work(i)
			case <-ctx.Done():
			}
		}()
	}
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if len(os.Args) > 1 && os.Args[1] == "seed" {
		if err := runSeed(ctx, os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "scale:", err)
			os.Exit(1)
		}
		return
	}
	o := parseFlags()
	if o.seedDocs > 0 {
		if err := seedDocuments(ctx, newClient(o.token), o.bases, o.fleet, o.seedDocs); err != nil {
			fmt.Fprintln(os.Stderr, "scale:", err)
			os.Exit(1)
		}
		fmt.Printf("%d users have a document\n", o.seedDocs)
		return
	}
	l := &load{o: o, client: newClient(o.token), byAgent: map[string]int{}, errs: map[string]int{}}
	rep := report{Started: time.Now().UTC(), Options: map[string]any{
		"replicas": len(o.bases), "runs": o.runs, "duration": o.duration.String(), "fanout_pct": o.fanout,
		"docs_pct": o.docs, "idle": o.idle, "stalled": o.stalled, "tokens": o.tokens,
	}}

	sctx, stopSampling := context.WithCancel(ctx)
	sampled := make(chan []sample, 1)
	go func() { sampled <- newSampler(o).run(sctx) }()

	stop := make(chan struct{})
	var users, held sync.WaitGroup
	hctx, release := context.WithCancel(ctx)
	defer release()
	stalled := make([]*stalledClient, o.stalled)
	l.arrive(ctx, &held, o.idle, func(i int) { l.idleChat(hctx, i) })
	l.arrive(ctx, &held, o.stalled, func(i int) {
		var err error
		if stalled[i], err = l.client.stall(hctx, o.bases[i%len(o.bases)], fmt.Sprintf("load-stalled-%d", i)); err != nil {
			l.fail(fmt.Errorf("stalled client: %w", err))
		}
	})
	l.arrive(ctx, &users, o.runs, func(i int) { l.user(ctx, stop, i) })

	select {
	case <-time.After(o.ramp + o.duration):
	case <-ctx.Done():
	}
	close(stop)
	users.Wait()
	rep.Seconds = time.Since(rep.Started).Seconds()
	rep.Idle = l.parked.Load()
	// While their connections are still held: does the run end without a reader?
	rep.Stalled = l.client.stalledOutcome(ctx, stalled)
	stopSampling()
	rep.Samples = <-sampled
	release()
	held.Wait()

	rep.Turns, rep.Queued, rep.ByAgent, rep.Broken, rep.Errors = l.turns.Load(), l.queued.Load(), l.byAgent, l.broken, l.errs
	rep.TTFT, rep.NoWait, rep.DocTTFT = l.ttft.summary(), l.noWait.summary(), l.docTTFT.summary()
	rep.Gap, rep.Wait = l.gap.summary(), l.wait.summary()
	rep.Failures = judge(o, rep)
	if err := write(o.out, rep); err != nil {
		fmt.Fprintln(os.Stderr, "scale:", err)
		os.Exit(2)
	}
	print(o, rep)
	if len(rep.Failures) > 0 {
		os.Exit(1)
	}
}

// judge holds the report to the pass criteria this program can check.
func judge(o options, r report) []string {
	var out []string
	if r.Turns == 0 {
		return []string{"no turn ended: nothing was measured"}
	}
	if d := time.Duration(r.TTFT.P95 * float64(time.Millisecond)); d > o.maxTTFT {
		out = append(out, fmt.Sprintf("time added to the first token, p95: %.0f ms, over %s", r.TTFT.P95, o.maxTTFT))
	}
	if d := time.Duration(r.Gap.P99 * float64(time.Millisecond)); d > o.maxGap {
		out = append(out, fmt.Sprintf("time added between tokens, p99: %.0f ms, over %s", r.Gap.P99, o.maxGap))
	}
	if r.Broken > 0 {
		out = append(out, fmt.Sprintf("%d answers with missing or repeated tokens", r.Broken))
	}
	if n := r.Idle; n < int64(o.idle) {
		out = append(out, fmt.Sprintf("%d of %d idle chats parked", n, o.idle))
	}
	if r.Stalled.Unfinished > 0 {
		out = append(out, fmt.Sprintf("%d runs whose client stopped reading did not finish", r.Stalled.Unfinished))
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

func write(dir string, r report) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	b, err := json.MarshalIndent(r, "", "  ")
	return errors.Join(err, os.WriteFile(filepath.Join(dir, "report.json"), b, 0o600))
}

func print(o options, r report) {
	fmt.Printf("%d turns in %.0f s (%v), %d queued, %d idle chats parked\n\n", r.Turns, r.Seconds, r.ByAgent, r.Queued, r.Idle)
	fmt.Printf("%-42s %9s %9s %9s %9s %10s\n", "added by loomcycle, ms", "p50", "p95", "p99", "max", "n")
	for _, row := range []struct {
		name string
		s    summary
	}{{"to a chat's first token", r.TTFT}, {"the same, queue wait left out", r.NoWait}, {"to the first token after a document write", r.DocTTFT}, {"between tokens", r.Gap}, {"queue wait of the queued turns", r.Wait}} {
		fmt.Printf("%-42s %9.1f %9.1f %9.1f %9.1f %10d\n", row.name, row.s.P50, row.s.P95, row.s.P99, row.s.Max, row.s.N)
	}
	if o.stalled > 0 {
		fmt.Printf("\nclients that stopped reading: %d, their runs finished: %d, not finished: %d\n", r.Stalled.Clients, r.Stalled.Finished, r.Stalled.Unfinished)
	}
	printSamples(r.Samples)
	for msg, n := range r.Errors {
		fmt.Printf("error ×%d: %s\n", n, msg)
	}
	fmt.Printf("\nreport: %s\n", filepath.Join(o.out, "report.json"))
	if len(r.Failures) == 0 {
		fmt.Println("PASS")
	}
	for _, f := range r.Failures {
		fmt.Println("FAIL:", f)
	}
}
