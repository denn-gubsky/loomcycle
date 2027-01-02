package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/denn-gubsky/loomcycle/internal/store/postgres"
)

func TestCheckStored_FindsALostTextAndTwoRunsAtOnce(t *testing.T) {
	dsn := newDatabase(t)
	if err := postgres.MigrateUp(dsn); err != nil {
		t.Fatal(err)
	}
	c, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	// s1: two turns one after the other, the second with a lost delta.
	// s2: two at once. s3: one that never ended beside one that did.
	if _, err := c.Exec(t.Context(), `
		INSERT INTO sessions (id, agent, created_at, tenant_id) SELECT 's' || n, 'a', now(), 't' FROM generate_series(1, 3) n;
		INSERT INTO runs (id, session_id, status, started_at, completed_at) VALUES
			('r1', 's1', 'completed', now(), now() + interval '2 s'),
			('r2', 's1', 'completed', now() + interval '2 s', now() + interval '4 s'),
			('r3', 's2', 'completed', now(), now() + interval '2 s'),
			('r4', 's2', 'completed', now() + interval '1 s', now() + interval '3 s'),
			('r5', 's3', 'running', now(), NULL),
			('r6', 's3', 'completed', now() + interval '1 s', now() + interval '2 s');
		INSERT INTO events (session_id, run_id, ts, type, payload) VALUES
			('s1', 'r1', now(), 'text', '{"text":"0:0;1:"}'),
			('s1', 'r1', now(), 'usage', '{"text":"no"}'),
			('s1', 'r1', now(), 'text', '{"text":"5;"}'),
			('s1', 'r2', now(), 'text', '{"text":"0:0;"}')`); err != nil {
		t.Fatal(err)
	}
	var k keeper
	k.add("r1", "0:0;1:5;", false)
	k.add("r2", "0:0;1:5;", true)
	k.add("", "a turn with no run is not kept", false)
	got, err := checkStored(t.Context(), dsn, time.Now().Add(-time.Minute), k.kept)
	if err != nil {
		t.Fatal(err)
	}
	if want := (storedReport{Compared: 2, Different: 1, DifferentLate: 1, Overlaps: 1, Running: 1}); got != want {
		t.Errorf("stored = %+v, want %+v", got, want)
	}
	if n := len(got.judge()); n != 2 {
		t.Errorf("%d failures, want 2: %v", n, got.judge())
	}
}

func TestReadLeases_CountsOnlyTheMeasuredTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replica.log")
	at := time.Date(2027, 1, 2, 10, 0, 0, 0, time.Local)
	line := func(d time.Duration, s string) string {
		return at.Add(d).Format("2006/01/02 15:04:05") + " " + s + "\n"
	}
	lost := "ERROR lease: lost while held; its work is stopped name=x"
	if err := os.WriteFile(path, []byte(line(-time.Minute, lost)+line(time.Minute, lost)+
		line(2*time.Minute, "WARN lease: renewal failed (will retry) err=x")+line(3*time.Minute, "INFO else")+line(time.Hour, lost)), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readLeases([]string{path}, at, at.Add(time.Hour))
	if want := (leaseReport{Lost: 1, Renewals: 1}); err != nil || got != want {
		t.Errorf("leases = %+v, %v; want %+v", got, err, want)
	}
	if _, err := readLeases([]string{path + ".gone"}, at, at); err == nil {
		t.Error("a missing log passes unnoticed")
	}
}

func TestCPUMeter_APartThatStartsAgainGoesOn(t *testing.T) {
	stat := filepath.Join(t.TempDir(), "cpu.stat")
	set := func(s string) {
		if err := os.WriteFile(stat, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m := cpuMeter{sources: []cpuSource{{name: "postgres", path: stat}}}
	for _, c := range []struct {
		stat string
		want float64
	}{
		{"usage_usec 5000000\nuser_usec 1\n", 0}, // what it used before the test is not the test's
		{"usage_usec 7000000\n", 2},
		{"usage_usec 1000000\n", 3}, // restarted
		{"usage_usec 1500000\n", 3.5},
	} {
		set(c.stat)
		if got := m.read(t.Context())["postgres"]; got != c.want {
			t.Errorf("after %q: %v s, want %v", c.stat, got, c.want)
		}
	}
	if err := os.Remove(stat); err != nil {
		t.Fatal(err)
	}
	if got := m.read(t.Context())["postgres"]; got != 3.5 {
		t.Errorf("while it is down: %v s, want 3.5", got)
	}
	if v, ok := m.read(t.Context())[cpuLoad]; !ok || v < 0 {
		t.Errorf("the load generator's own time = %v, %v", v, ok)
	}
}

func TestParseTimes(t *testing.T) {
	for in, want := range map[string]float64{"0:01.25": 1.25, "01:02:03": 3723, "2-00:00:10": 172810} {
		if got, err := parsePSTime(in); err != nil || got != want {
			t.Errorf("ps time %q = %v, %v; want %v", in, got, err, want)
		}
	}
	// user+nice+system+irq+softirq+steal; idle and iowait are not busy.
	if got, err := parseMachine("cpu  100 100 100 9999 9999 100 100 100 0 0"); err != nil || got != 6 {
		t.Errorf("machine = %v, %v; want 6", got, err)
	}
}

func TestInspect_WhatTheMeasuredTimeCameTo(t *testing.T) {
	from := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	busy := float64(runtime.NumCPU())
	var s []sample
	for i := range 100 {
		x := sample{At: from.Add(time.Duration(i) * time.Second), Replicas: 2, PoolWaits: float64(i), Goroutines: 100, HeapBytes: 1 << 30,
			CPU: map[string]float64{cpuMachine: float64(i) * busy * 0.9}}
		if i >= 50 { // a replica was down at 50 and counts from zero since
			x.PoolWaits = float64(i - 50)
		}
		if i == 50 {
			x.Replicas = 1
		}
		if i > 80 {
			x.HeapBytes *= 1.2
		}
		s = append(s, x)
	}
	r := report{Samples: s, measured: measured{Turns: 1}, Steps: []stepReport{{From: from, To: from.Add(99 * time.Second)}}}
	o := options{bases: []string{"a", "b"}, flat: 10 * time.Second, maxTTFT: time.Second, maxGap: time.Second}
	r.inspect(o)
	if r.PoolWaits != 49+48 {
		t.Errorf("pool waits = %v, want 97", r.PoolWaits)
	}
	got := strings.Join(judge(o, r), "\n")
	if !strings.Contains(got, "90% busy") || !strings.Contains(got, "heap grew") || strings.Contains(got, "goroutines") {
		t.Errorf("failures:\n%s\nwant the busy machine and the heap only", got)
	}
	r.Samples = s[:20]
	r.inspect(o)
	if got := r.Memory.judge(); len(got) != 1 {
		t.Errorf("ten samples say %v about memory, want that they are too few", got)
	}
}

func TestJudge_TheTimeAfterMustEndWell(t *testing.T) {
	r := report{measured: measured{Turns: 1}, After: &measured{Errors: map[string]int{"run: no database": 9}}, AfterEnd: &measured{Turns: 5}}
	o := options{maxTTFT: time.Second, maxGap: time.Second}
	if got := judge(o, r); len(got) != 0 {
		t.Errorf("a service that is well again fails: %v", got)
	}
	r.After.Broken, r.AfterEnd.Errors = 1, map[string]int{"run: no database": 1}
	if got := judge(o, r); len(got) != 2 {
		t.Errorf("a broken answer and errors to the end give %v, want 2 failures", got)
	}
}
