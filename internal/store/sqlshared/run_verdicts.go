package sqlshared

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// runVerdictsBatch keeps a statement's arguments under every backend's limit.
const runVerdictsBatch = 500

// RunVerdictPut implements store.RunVerdictStore.
func RunVerdictPut(ctx context.Context, q Querier, v store.RunVerdict) error {
	if _, err := q.Exec(ctx, `INSERT INTO run_verdicts (run_id, round, at, verdict, ruled_by, ruled_by_tenant)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (run_id, round, at) DO NOTHING`,
		v.RunID, v.Round, q.Dialect().TimeArg(v.At), v.Verdict, v.RuledBy, v.RuledByTenant); err != nil {
		return fmt.Errorf("put run verdict: %w", err)
	}
	return nil
}

// RunVerdictsOf implements store.RunVerdictStore.
func RunVerdictsOf(ctx context.Context, q Querier, runIDs []string) (map[string][]store.RunVerdict, error) {
	out := map[string][]store.RunVerdict{}
	for batch := range slices.Chunk(runIDs, runVerdictsBatch) {
		if err := runVerdictsOf(ctx, q, batch, out); err != nil {
			return nil, fmt.Errorf("read run verdicts: %w", err)
		}
	}
	return out, nil
}

func runVerdictsOf(ctx context.Context, q Querier, runIDs []string, out map[string][]store.RunVerdict) error {
	args := make([]any, len(runIDs))
	for i, id := range runIDs {
		args[i] = id
	}
	rows, err := q.Query(ctx, `SELECT run_id, round, at, verdict, ruled_by, ruled_by_tenant FROM run_verdicts
		WHERE run_id IN (?`+strings.Repeat(", ?", len(args)-1)+`) ORDER BY run_id, at, round`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var v store.RunVerdict
		if err := rows.Scan(&v.RunID, &v.Round, q.Dialect().TimeDest(&v.At), &v.Verdict, &v.RuledBy, &v.RuledByTenant); err != nil {
			return err
		}
		v.At = v.At.UTC()
		out[v.RunID] = append(out[v.RunID], v)
	}
	return rows.Err()
}
