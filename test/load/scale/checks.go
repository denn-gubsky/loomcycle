package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// maxKept bounds how many answers are compared with what was stored.
const maxKept = 2000

// keeper keeps an even sample of the answers received, as hashes by run.
type keeper struct {
	mu   sync.Mutex
	seen int
	kept []keptAnswer
}

type keptAnswer struct {
	run  string
	late bool // from after the measured time, when Postgres may have been away
	text [sha256.Size]byte
}

func (k *keeper) add(run, text string, late bool) {
	if run == "" {
		return
	}
	a := keptAnswer{run: run, late: late, text: sha256.Sum256([]byte(text))}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.seen++
	if len(k.kept) < maxKept {
		k.kept = append(k.kept, a)
	} else if i := rand.IntN(k.seen); i < maxKept {
		k.kept[i] = a
	}
}

// storedReport is what the store holds of the turns, read once they are over.
type storedReport struct {
	Compared  int `json:"answers_compared"`
	Different int `json:"answers_stored_differently"`
	// Of Different, those from after the measured time.
	DifferentLate int `json:"of_them_after_the_measured_time"`
	// Overlapping runs of one chat: its lock did not hold.
	Overlaps int `json:"runs_at_once_on_a_chat"`
	// Runs still marked running. Those of a lost replica are, until the
	// sweeper of another ends them.
	Running int `json:"runs_left_running"`
}

// checkStored compares the kept answers with the transcript's rows and looks
// for two runs at once on a chat, over the runs that started since.
func checkStored(ctx context.Context, dsn string, since time.Time, kept []keptAnswer) (storedReport, error) {
	var out storedReport
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return out, err
	}
	defer c.Close(context.WithoutCancel(ctx))
	for _, k := range kept {
		rows, err := c.Query(ctx, `SELECT payload FROM events WHERE run_id = $1 AND type = 'text' ORDER BY seq`, k.run)
		if err != nil {
			return out, err
		}
		payloads, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
		if err != nil {
			return out, err
		}
		text := ""
		for _, p := range payloads {
			var ev struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(p, &ev); err != nil {
				return out, fmt.Errorf("run %s: %w", k.run, err)
			}
			text += ev.Text
		}
		out.Compared++
		if sha256.Sum256([]byte(text)) != k.text {
			out.Different++
			if k.late {
				out.DifferentLate++
			}
		}
	}
	// Only finished runs: one that died with its replica has no end of its own.
	// The window compares neighbours, which is enough to find an overlap.
	err = c.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 'completed' AND before > started_at), count(*) FILTER (WHERE status = 'running')
		FROM (SELECT status, started_at, lag(completed_at) OVER (PARTITION BY session_id, status ORDER BY started_at) AS before
			FROM runs WHERE started_at >= $1 AND NOT interactive) r`, since).Scan(&out.Overlaps, &out.Running)
	return out, err
}

func (r storedReport) judge() []string {
	var out []string
	if n := r.Different - r.DifferentLate; n > 0 {
		out = append(out, fmt.Sprintf("%d of %d answers are stored differently than they were streamed", n, r.Compared))
	}
	if r.DifferentLate > 0 {
		out = append(out, fmt.Sprintf("after the measured time: %d answers are stored differently than they were streamed", r.DifferentLate))
	}
	if r.Overlaps > 0 {
		out = append(out, fmt.Sprintf("two runs at once on a chat, %d times", r.Overlaps))
	}
	return out
}

// leaseReport counts what the replicas logged about their leases.
type leaseReport struct {
	Lost     int `json:"lost"`
	Renewals int `json:"failed_renewals"`
}

// readLeases counts the lease lines the logs got in [from, to).
func readLeases(logs []string, from, to time.Time) (leaseReport, error) {
	var out leaseReport
	var errs []error
	for _, path := range logs {
		// #nosec G304 -- a load-test tool run by a developer; the path is its own flag
		f, err := os.Open(path)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(nil, 4<<20)
		for sc.Scan() {
			line := sc.Text()
			lost := strings.Contains(line, "lease: lost while held")
			if !lost && !strings.Contains(line, "lease: renewal failed") {
				continue
			}
			const stamp = "2006/01/02 15:04:05"
			at, err := time.ParseInLocation(stamp, line[:min(len(line), len(stamp))], time.Local)
			if err == nil && (at.Before(from.Truncate(time.Second)) || !at.Before(to)) {
				continue
			}
			if lost {
				out.Lost++
			} else {
				out.Renewals++
			}
		}
		errs = append(errs, sc.Err(), f.Close())
	}
	return out, errors.Join(errs...)
}
