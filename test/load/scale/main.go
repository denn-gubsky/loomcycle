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
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type options struct {
	bases    []string
	token    string
	runs     int
	steps    []int
	chatLen  int
	signedIn bool
	mayDie   int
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
	var bases, steps string
	flag.StringVar(&bases, "base-url", "http://127.0.0.1:8787", "replicas, comma-separated; each turn goes to one of them at random")
	flag.StringVar(&o.token, "token", os.Getenv("LOOMCYCLE_AUTH_TOKEN"), "bearer (default $LOOMCYCLE_AUTH_TOKEN)")
	flag.IntVar(&o.runs, "runs", 50, "users working at once, each with one turn in progress")
	flag.StringVar(&steps, "steps", "", "raise the users step by step, e.g. 100,200,350, each for --duration, and stop at the first step that fails; takes the place of --runs")
	flag.DurationVar(&o.duration, "duration", 2*time.Minute, "how long to start new turns")
	flag.DurationVar(&o.ramp, "ramp", 10*time.Second, "time over which the users arrive, at each step")
	flag.IntVar(&o.chatLen, "turns-per-chat", 20, "turns after which a user starts a new chat: each turn reads all those before it")
	flag.BoolVar(&o.signedIn, "sign-in", false, "work as the seeder's users, each with a token of its own in its own tenant; needs an admin's bearer")
	flag.IntVar(&o.mayDie, "replicas-may-die", 0, "pass: times a replica may stop answering, for a run in which some are killed or replaced")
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
	flag.IntVar(&o.users, "users", 10000, "with --sign-in and --seed-documents: the seeder's --users")
	flag.IntVar(&o.tenants, "tenants", 20, "with --sign-in and --seed-documents: the seeder's --tenants")
	flag.Parse()
	for _, b := range strings.Split(bases, ",") {
		if b = strings.TrimRight(strings.TrimSpace(b), "/"); b != "" {
			o.bases = append(o.bases, b)
		}
	}
	for _, f := range strings.FieldsFunc(steps, func(r rune) bool { return r == ',' }) {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || len(o.steps) > 0 && n <= o.steps[len(o.steps)-1] {
			fmt.Fprintln(os.Stderr, "scale: --steps must be rising numbers of users")
			os.Exit(2)
		}
		o.steps, o.runs = append(o.steps, n), n
	}
	if len(o.steps) == 0 {
		o.steps = []int{o.runs}
	}
	if len(o.bases) == 0 || o.token == "" || o.steps[0] < 1 || o.fanout < 0 || o.docs < 0 || o.fanout+o.docs > 100 || o.sample <= 0 || o.chatLen < 1 {
		fmt.Fprintln(os.Stderr, "scale: needs --base-url, --token, at least 1 user and 1 turn per chat, --sample > 0, and --fanout + --docs within 100")
		os.Exit(2)
	}
	if o.signedIn || o.seedDocs > 0 {
		if err := o.check(); err != nil || max(o.runs, o.idle, o.stalled, o.seedDocs) > o.users {
			fmt.Fprintf(os.Stderr, "scale: --runs, --idle, --stalled and --seed-documents must be within --users (%v)\n", err)
			os.Exit(2)
		}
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
	measured
	Steps    []stepReport   `json:"steps,omitempty"`
	Tenants  []tenantReport `json:"tenants,omitempty"`
	AllWaits summary        `json:"wait_of_all_turns"`
	Outages  []outage       `json:"replica_outages,omitempty"`
	// From a turn lost with its replica to the chat's next answer.
	Recovery summary       `json:"chat_back_after_a_lost_replica"`
	Idle     int64         `json:"idle_chats_parked"`
	IdleLost int64         `json:"idle_chats_lost_with_a_replica"`
	Stalled  stalledReport `json:"stalled_clients"`
	Samples  []sample      `json:"samples"`
	Failures []string      `json:"failures"`
}

// stepReport is what one number of users came to, its arrivals left out.
type stepReport struct {
	Users int `json:"users"`
	measured
	Failures []string `json:"failures"`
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
	l := &load{o: o, client: newClient(o.token), targets: newTargets(o.bases), whole: newMeasure(), waits: make([]hist, o.tenants)}
	if o.signedIn {
		if err := l.signIn(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "scale:", err)
			os.Exit(2)
		}
	}
	rep := report{Started: time.Now().UTC(), Options: map[string]any{
		"replicas": len(o.bases), "runs": o.runs, "duration": o.duration.String(), "fanout_pct": o.fanout,
		"docs_pct": o.docs, "turns_per_chat": o.chatLen, "signed_in": o.signedIn, "idle": o.idle, "stalled": o.stalled, "tokens": o.tokens,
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
		if stalled[i], err = l.client.stall(hctx, o.bases[i%len(o.bases)], l.who(i, o.stalled, "load-stalled")); err != nil {
			l.fail(fmt.Errorf("stalled client: %w", err))
		}
	})
	rep.Steps = l.climb(ctx, &users, stop)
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

	rep.measured, rep.Outages = l.whole.report(), l.targets.seen()
	rep.AllWaits, rep.Recovery, rep.IdleLost = l.allWaits.summary(), l.recovery.summary(), l.idleLost.Load()
	// By steps, a tenant's median mixes an idle server's waits with a full one's.
	if o.signedIn && len(o.steps) == 1 {
		rep.Tenants = l.tenantReports()
	}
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
	if r.Turns == 0 {
		return r.judge(o)
	}
	var out []string
	if len(r.Steps) < 2 {
		out = r.judge(o)
	} else {
		for _, s := range r.Steps {
			for _, f := range s.Failures {
				out = append(out, fmt.Sprintf("at %d users: %s", s.Users, f))
			}
		}
	}
	out = append(out, judgeTenants(r.Tenants, r.AllWaits)...)
	if n := len(r.Outages); n > o.mayDie {
		out = append(out, fmt.Sprintf("a replica stopped answering %d times, over %d", n, o.mayDie))
	}
	if n := r.Idle; n < int64(o.idle) {
		out = append(out, fmt.Sprintf("%d of %d idle chats parked", n, o.idle))
	}
	if r.Stalled.Unfinished > 0 {
		out = append(out, fmt.Sprintf("%d runs whose client stopped reading did not finish", r.Stalled.Unfinished))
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
	if len(r.Steps) > 1 {
		fmt.Printf("\n%-8s %8s %14s %14s %10s\n", "users", "turns", "first p95, ms", "gap p99, ms", "")
		for _, s := range r.Steps {
			verdict := "pass"
			if len(s.Failures) > 0 {
				verdict = "FAIL"
			}
			fmt.Printf("%-8d %8d %14.1f %14.1f %10s\n", s.Users, s.Turns, s.TTFT.P95, s.Gap.P99, verdict)
		}
	}
	if n := len(r.Tenants); n > 1 {
		fmt.Printf("\nwait for a slot, median: %.0f ms over all turns", r.AllWaits.P50)
		for _, t := range []tenantReport{r.Tenants[0], r.Tenants[n-1]} {
			fmt.Printf(", %.0f ms in %s (%d users)", t.Wait.P50, t.Tenant, t.Users)
		}
		fmt.Println()
	}
	if len(r.Outages) > 0 {
		fmt.Printf("\nreplicas lost %d times, with %d turns and %d idle chats; a chat was back after %.0f ms at the median, %.0f ms at most\n",
			len(r.Outages), r.Lost, r.IdleLost, r.Recovery.P50, r.Recovery.Max)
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
