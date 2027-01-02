package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// sample is the state of the replicas (summed) and of Postgres at one moment.
type sample struct {
	At         time.Time `json:"at"`
	Replicas   int       `json:"replicas_answering"`
	Goroutines float64   `json:"goroutines"`
	HeapBytes  float64   `json:"heap_bytes"`
	Active     float64   `json:"active"`
	Queued     float64   `json:"queued"`
	Lent       float64   `json:"lent"`
	// Waits for a free database connection, and the time spent in them.
	PoolWaits    float64 `json:"pool_waits"`
	PoolWaitSecs float64 `json:"pool_wait_seconds"`
	// Seconds of processor time each part has used since the test began.
	CPU map[string]float64 `json:"cpu_seconds,omitempty"`
	// By application_name, which run.sh sets from what they are for.
	ByPurpose   map[string]int `json:"pg_connections_by_purpose,omitempty"`
	Connections int            `json:"pg_connections,omitempty"`
	Commits     int64          `json:"pg_commits,omitempty"`
	WALBytes    int64          `json:"pg_wal_bytes,omitempty"`
	DeadRows    int64          `json:"pg_dead_rows,omitempty"`
}

type sampler struct {
	cpu  cpuMeter
	o    options
	http *http.Client
}

func newSampler(o options) *sampler {
	return &sampler{o: o, cpu: cpuMeter{sources: o.cpu}, http: &http.Client{Timeout: 4 * time.Second}}
}

func (s *sampler) run(ctx context.Context) []sample {
	var out []sample
	t := time.NewTicker(s.o.sample)
	defer t.Stop()
	for {
		if got := s.once(ctx); ctx.Err() == nil {
			out = append(out, got)
		}
		select {
		case <-ctx.Done():
			return out
		case <-t.C:
		}
	}
}

func (s *sampler) once(ctx context.Context) sample {
	out := sample{At: time.Now().UTC(), CPU: s.cpu.read(ctx)}
	for _, base := range s.o.bases {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/metrics", nil)
		if err != nil {
			continue
		}
		req.Header.Set("Authorization", "Bearer "+s.o.token)
		resp, err := s.http.Do(req)
		if err != nil {
			continue
		}
		if resp.StatusCode == http.StatusOK {
			out.Replicas++
			out.addMetrics(resp.Body)
		}
		resp.Body.Close()
	}
	if s.o.pgDSN != "" {
		s.postgres(ctx, &out)
	}
	return out
}

func (s *sample) addMetrics(r io.Reader) {
	into := map[string]*float64{
		"loomcycle_process_goroutines":                  &s.Goroutines,
		"loomcycle_process_heap_alloc_bytes":            &s.HeapBytes,
		"loomcycle_concurrency_active":                  &s.Active,
		"loomcycle_concurrency_queued":                  &s.Queued,
		"loomcycle_concurrency_lent":                    &s.Lent,
		"loomcycle_db_pool_wait_total":                  &s.PoolWaits,
		"loomcycle_db_pool_wait_duration_seconds_total": &s.PoolWaitSecs,
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		name, _, _ := strings.Cut(sc.Text(), " ")
		name, _, _ = strings.Cut(name, "{")
		if at := into[name]; at != nil {
			if v, err := strconv.ParseFloat(sc.Text()[strings.LastIndexByte(sc.Text(), ' ')+1:], 64); err == nil {
				*at += v
			}
		}
	}
}

// postgres reads over a connection of its own, opened each time: the test
// restarts Postgres.
func (s *sampler) postgres(ctx context.Context, out *sample) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	c, err := pgx.Connect(ctx, s.o.pgDSN)
	if err != nil {
		return
	}
	defer c.Close(context.WithoutCancel(ctx))
	_ = c.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'client backend' AND pid <> pg_backend_pid()),
		(SELECT sum(xact_commit)::bigint FROM pg_stat_database),
		pg_wal_lsn_diff(pg_current_wal_lsn(), '0/0')::bigint,
		(SELECT COALESCE(sum(n_dead_tup), 0)::bigint FROM pg_stat_user_tables)`).
		Scan(&out.Connections, &out.Commits, &out.WALBytes, &out.DeadRows)
	rows, err := c.Query(ctx, `SELECT COALESCE(NULLIF(application_name, ''), 'unnamed'), count(*)
		FROM pg_stat_activity WHERE backend_type = 'client backend' AND pid <> pg_backend_pid() GROUP BY 1`)
	if err != nil {
		return
	}
	out.ByPurpose = map[string]int{}
	var name string
	var n int
	if _, err := pgx.ForEachRow(rows, []any{&name, &n}, func() error { out.ByPurpose[name] = n; return nil }); err != nil {
		out.ByPurpose = nil
	}
}

func printSamples(s []sample) {
	if len(s) < 2 {
		return
	}
	first, last := s[0], s[len(s)-1]
	peak := sample{ByPurpose: map[string]int{}}
	for _, x := range s {
		peak.Goroutines, peak.HeapBytes = max(peak.Goroutines, x.Goroutines), max(peak.HeapBytes, x.HeapBytes)
		peak.Active, peak.Queued, peak.Lent = max(peak.Active, x.Active), max(peak.Queued, x.Queued), max(peak.Lent, x.Lent)
		peak.Connections = max(peak.Connections, x.Connections)
		for name, n := range x.ByPurpose {
			peak.ByPurpose[name] = max(peak.ByPurpose[name], n)
		}
	}
	fmt.Printf("\npeaks over all replicas: %.0f active, %.0f queued, %.0f lent, %.0f goroutines, %.0f MiB heap\n",
		peak.Active, peak.Queued, peak.Lent, peak.Goroutines, peak.HeapBytes/(1<<20))
	if secs := last.At.Sub(first.At).Seconds(); first.Commits > 0 && last.Commits > first.Commits && secs > 0 {
		fmt.Printf("postgres: %d connections at most, %.0f commits/s, %.2f MiB of WAL/s, %d dead rows at the end\n",
			peak.Connections, float64(last.Commits-first.Commits)/secs, float64(last.WALBytes-first.WALBytes)/secs/(1<<20), last.DeadRows)
		fmt.Printf("connections at most, by purpose: %v\n", peak.ByPurpose)
	}
}
