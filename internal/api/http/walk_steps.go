package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
	"github.com/denn-gubsky/loomcycle/internal/walkaccess"
)

// The bounds of one page of a walk's steps (RFC JT).
const (
	// maxStepText cuts one answer or error, and a page ends with the step at
	// which its texts reach maxStepsPageText.
	maxStepText      = 16 << 10
	maxStepsPageText = 1 << 20
	maxStepMembers   = 100
)

// stepMembersBatch is how many member runs are read at once: each row holds
// its whole answer.
const stepMembersBatch = 200

// stepClockSlack is how much earlier than its step a member may have started,
// by a clock set back in between.
const stepClockSlack = time.Minute

const stepCursorPrefix = "step_"

var errStepCursorInvalid = errors.New("cursor must be a next_cursor this endpoint returned")

// walkStepEntry is one step with where it stands in the walk's record.
type walkStepEntry struct {
	seq  int64
	step connector.WalkStep
}

// walkSteps reads one page of a team walk's steps for the principal on ctx.
// after is the previous page's cursor.
//
// The gate is walkRuns': a walk the caller may not read is answered as one
// that does not exist, and each member is held to the same rule. A colleague
// whom a rule shows the walk as a row gets the steps and their labels, without
// what was said in them; one who may open it gets that too, and each page is
// recorded first.
func (s *Server) walkSteps(ctx context.Context, walkID string, limit int, cursor string) (connector.WalkSteps, error) {
	var none connector.WalkSteps
	if !validIdent(walkID) {
		return none, errWalkIDInvalid
	}
	after := int64(0)
	if cursor != "" {
		n, err := strconv.ParseInt(strings.TrimPrefix(cursor, stepCursorPrefix), 10, 64)
		if err != nil || n <= 0 || !strings.HasPrefix(cursor, stepCursorPrefix) {
			return none, errStepCursorInvalid
		}
		after = n
	}
	walk, err := s.tenantStore(ctx).GetRun(ctx, walkID)
	if err != nil {
		return none, err
	}
	tree, view := s.runTree(ctx), walkaccess.Of(ctx, walk)
	if view == walkaccess.Hidden || store.WalkTeam(walk.AgentID) == "" || !tree.ReachesKnown(runLink(walk)) {
		return none, &store.ErrNotFound{Kind: "run", ID: walkID}
	}

	if view == walkaccess.Open {
		if err := s.RecordWalkOpened(ctx, walk, "steps"); err != nil {
			return none, err
		}
	}

	entries, recorded, err := s.readWalkSteps(ctx, walk)
	if err != nil {
		return none, err
	}
	out := connector.WalkSteps{WalkID: walkID, Status: string(walk.Status), Terminal: connector.WalkTerminal(walk.Result),
		Recorded: recorded, Steps: []connector.WalkStep{}, ByWithheld: view != walkaccess.Full}
	first := 0
	for first < len(entries) && entries[first].seq <= after {
		first++
	}
	end := min(first+limit, len(entries))
	page := entries[first:end]
	if view >= walkaccess.Open {
		lo, hi := int64(0), int64(0)
		if first > 0 {
			lo = entries[first-1].seq
		}
		if end < len(entries) {
			hi = entries[end].seq
		}
		if err := s.addStepDecisions(ctx, walk, page, lo, hi); err != nil {
			return none, err
		}
	} else {
		out.Content = walkaccess.Withheld
		for i := range page {
			page[i].step.Error = ""
		}
	}
	readable := func(r store.Run) walkaccess.View {
		if !tree.ReachesKnown(runLink(r)) {
			return walkaccess.Hidden
		}
		if of := walkaccess.Of(ctx, r); of < view {
			return of
		}
		return view
	}
	members, err := s.addStepMembers(ctx, walk, page, readable)
	if err != nil {
		return none, err
	}
	if err := s.addStepVerdicts(ctx, walk, page, members); err != nil {
		return none, err
	}

	texts := 0
	for i := range page {
		st := &page[i].step
		st.Error, _ = cutStepText(st.Error)
		texts += len(st.Error) + len(st.Decision)
		for j := range st.Members {
			m := &st.Members[j]
			if err := s.addVerdictFeedback(ctx, m, members[m.RunID]); err != nil {
				return none, err
			}
			texts += len(m.Answer)
			for _, v := range m.Verdicts {
				texts += len(v.Feedback)
			}
		}
		out.Steps = append(out.Steps, *st)
		if at := first + i; at+1 < len(entries) && (i+1 == len(page) || texts >= maxStepsPageText) {
			out.NextCursor = stepCursorPrefix + strconv.FormatInt(page[i].seq, 10)
			break
		}
	}
	return out, nil
}

// ListWalkSteps is the connector side of GET /v1/walks/{walk_id}/steps (MCP
// list_walk_steps and the gRPC ListWalkSteps), through the same walkSteps.
func (s *Server) ListWalkSteps(ctx context.Context, walkID string, limit int, cursor string) (connector.WalkSteps, error) {
	if limit == 0 {
		limit = connector.DefaultWalkStepsPage
	}
	if limit < 1 || limit > connector.MaxWalkStepsPage {
		return connector.WalkSteps{}, fmt.Errorf("%w: limit must be 1..%d", connector.ErrInvalidWalkSteps, connector.MaxWalkStepsPage)
	}
	if s.store == nil {
		return connector.WalkSteps{}, &store.ErrNotFound{Kind: "run", ID: walkID}
	}
	out, err := s.walkSteps(ctx, walkID, limit, cursor)
	if errors.Is(err, errWalkIDInvalid) || errors.Is(err, errStepCursorInvalid) {
		return connector.WalkSteps{}, fmt.Errorf("%w: %w", connector.ErrInvalidWalkSteps, err)
	}
	return out, err
}

// readWalkSteps reads every step of the walk and says how complete the record
// is. The whole record is read for each page: completeness is a property of
// all of it, and its rows are small and few beside the members'.
func (s *Server) readWalkSteps(ctx context.Context, walk store.Run) ([]walkStepEntry, string, error) {
	rows, err := s.store.TranscriptRows(ctx, walk.SessionID, store.TranscriptQuery{
		Types: []string{string(providers.EventTeamProgress), string(providers.EventTeamStep)}})
	if err != nil {
		return nil, "", err
	}
	type row struct {
		store.Event
		ev providers.Event
	}
	var record []row
	over := map[int]bool{} // visits whose end is recorded
	visits, steps := 0, 0
	for _, r := range rows {
		var ev providers.Event
		if r.RunID != walk.ID || json.Unmarshal(r.Payload, &ev) != nil {
			continue
		}
		switch {
		case ev.TeamStep != nil:
			steps++
			over[ev.TeamStep.Visit] = true
		case ev.TeamProgress != nil:
			if ev.TeamProgress.Visit > 0 {
				visits++
			}
		default:
			continue
		}
		record = append(record, row{r, ev})
	}
	live := !store.IsTerminalRunStatus(walk.Status)
	if steps == 0 {
		// No step is recorded: the server kept none, or the walk is still in
		// its first state, or its server died there.
		completed := walk.Status == store.RunCompleted
		if visits > 1 || visits == 1 && completed || len(record) == 0 && !live {
			return nil, connector.StepsNone, nil
		}
	}

	recorded := connector.StepsFull
	var out []walkStepEntry
	for i, r := range record {
		if st := r.ev.TeamStep; st != nil {
			out = append(out, walkStepEntry{r.Seq, connector.WalkStep{TeamStepInfo: *st, EndedAt: st.EndedAt.Format(time.RFC3339Nano)}})
			continue
		}
		p := r.ev.TeamProgress
		if p.Visit == 0 || over[p.Visit] {
			continue
		}
		outcome := connector.StepRunning
		if !live || i+1 < len(record) {
			outcome, recorded = connector.StepUnfinished, connector.StepsPartial
		}
		out = append(out, walkStepEntry{r.Seq, connector.WalkStep{TeamStepInfo: providers.TeamStepInfo{
			State: p.State, Visit: p.Visit, Outcome: outcome, StartedAt: r.Timestamp.UTC()}}})
	}
	return out, recorded, nil
}

// addStepDecisions gives the page's decision steps their answers. The records
// of a page's visits lie between its neighbours' (lo and hi, 0 for none).
func (s *Server) addStepDecisions(ctx context.Context, walk store.Run, page []walkStepEntry, lo, hi int64) error {
	at := map[int]*connector.WalkStep{}
	for i := range page {
		// An unfinished step does not know its handler.
		if h := page[i].step.Handler; h == teamgraph.HandlerDecision || h == "" {
			at[page[i].step.Visit] = &page[i].step
		}
	}
	if len(at) == 0 {
		return nil
	}
	rows, err := s.store.TranscriptRows(ctx, walk.SessionID, store.TranscriptQuery{After: lo, Before: hi,
		Types: []string{string(providers.EventTeamDecision)}})
	if err != nil {
		return err
	}
	for _, r := range rows {
		var ev providers.Event
		if r.RunID != walk.ID || json.Unmarshal(r.Payload, &ev) != nil || ev.TeamDecision == nil {
			continue
		}
		if st := at[ev.TeamDecision.Visit]; st != nil {
			st.Decision = ev.TeamDecision.Answer
		}
	}
	return nil
}

// addStepMembers lists the runs each step of the page started: the walk run's
// own children with the step's visit. A run a member started carries the
// visit too, and is no child of the walk.
//
// A walk works one state at a time, so its children come in the order of their
// visits and the page's are one stretch of them. It stops early once the texts
// fill a page: the steps after that one are not on it.
//
// It returns what the caller may see of each run it listed.
func (s *Server) addStepMembers(ctx context.Context, walk store.Run, page []walkStepEntry, view func(store.Run) walkaccess.View) (map[string]stepMember, error) {
	listed := map[string]stepMember{}
	at := map[int]*connector.WalkStep{}
	var from time.Time
	last := 0
	for i := range page {
		st := &page[i].step
		if st.Visit == 0 {
			continue
		}
		if at[st.Visit] = st; from.IsZero() {
			from = st.StartedAt
		}
		last = max(last, st.Visit)
	}
	if last == 0 {
		return listed, nil
	}
	cursor := store.EncodeRunCursor(from.Add(-stepClockSlack), "0")
	for texts := 0; ; {
		runs, next, err := s.store.ListChildRuns(ctx, walk.TenantID, walk.ID, stepMembersBatch, cursor)
		if err != nil {
			return nil, fmt.Errorf("read the walk's members: %w", err)
		}
		for _, r := range runs {
			if r.ParentContext == nil || r.ParentContext.StateVisit == 0 {
				continue
			}
			visit := r.ParentContext.StateVisit
			if visit > last {
				return listed, nil
			}
			st, sees := at[visit], view(r)
			if st == nil || sees == walkaccess.Hidden {
				continue
			}
			if len(st.Members) == maxStepMembers {
				st.MembersTruncated = true
				continue
			}
			m := connector.WalkStepMember{RunID: r.ID, Agent: r.Agent, Status: string(r.Status)}
			if sees >= walkaccess.Open {
				m.Answer, m.AnswerTruncated = cutStepText(runFinalText(r.Result))
			}
			st.Members = append(st.Members, m)
			listed[r.ID] = stepMember{session: r.SessionID, view: sees}
			if texts += len(m.Answer); texts >= maxStepsPageText {
				last = min(last, visit)
			}
		}
		if next == "" {
			return listed, nil
		}
		cursor = next
	}
}

// stepMember is a run on a page: the session its transcript is in, and how much
// of it the caller may see.
type stepMember struct {
	session string
	view    walkaccess.View
}

// addStepVerdicts lists the rulings on each member's answers. Who ruled is for
// the walk's own user and the operators only. A colleague is not told, and that
// does not follow from what else a rule shows them: this asks for Full, never
// for whether the content is shown.
func (s *Server) addStepVerdicts(ctx context.Context, walk store.Run, page []walkStepEntry, members map[string]stepMember) error {
	if len(members) == 0 {
		return nil
	}
	verdicts, err := s.store.RunVerdictsOf(ctx, slices.Sorted(maps.Keys(members)))
	if err != nil {
		return err
	}
	for i := range page {
		for j := range page[i].step.Members {
			m := &page[i].step.Members[j]
			for _, v := range verdicts[m.RunID] {
				out := connector.WalkStepVerdict{Verdict: v.Verdict, Round: v.Round, At: v.At.Format(time.RFC3339Nano)}
				if members[m.RunID].view == walkaccess.Full {
					if out.By = v.RuledBy; out.By != "" && v.RuledByTenant != walk.TenantID {
						out.ByTenant = v.RuledByTenant
					}
				}
				m.Verdicts = append(m.Verdicts, out)
			}
		}
	}
	return nil
}

// addVerdictFeedback gives each sent_back verdict of m what the reviewer wrote:
// the user turn that follows the verdict in the run's transcript. It is part of
// what was said, so whoever may open the run reads it.
func (s *Server) addVerdictFeedback(ctx context.Context, m *connector.WalkStepMember, of stepMember) error {
	sentBack := func(v connector.WalkStepVerdict) bool { return v.Verdict == providers.VerdictSentBack }
	if of.view < walkaccess.Open || !slices.ContainsFunc(m.Verdicts, sentBack) {
		return nil
	}
	rows, err := s.store.TranscriptRows(ctx, of.session, store.TranscriptQuery{
		Types: []string{string(providers.EventReviewVerdict), "user_input"}})
	if err != nil {
		return err
	}
	var at *connector.WalkStepVerdict // the verdict whose turn comes next
	for _, r := range rows {
		if r.RunID != m.RunID {
			continue
		}
		if r.Type == "user_input" {
			if at != nil {
				at.Feedback, at.FeedbackTruncated = cutStepText(userInputText(r))
				at = nil
			}
			continue
		}
		at = nil
		var ev providers.Event
		if json.Unmarshal(r.Payload, &ev) != nil || ev.ReviewVerdict == nil {
			continue
		}
		round, when := ev.ReviewVerdict.Round, ev.ReviewVerdict.At.UTC().Format(time.RFC3339Nano)
		if i := slices.IndexFunc(m.Verdicts, func(v connector.WalkStepVerdict) bool {
			return sentBack(v) && v.Round == round && v.At == when
		}); i >= 0 {
			at = &m.Verdicts[i]
		}
	}
	return nil
}

func runFinalText(result json.RawMessage) string {
	var r runResultRecord
	if len(result) == 0 || json.Unmarshal(result, &r) != nil {
		return ""
	}
	return r.FinalText
}

// cutStepText cuts a text to maxStepText on a whole character.
func cutStepText(text string) (string, bool) {
	if len(text) <= maxStepText {
		return text, false
	}
	n := maxStepText
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n], true
}

// handleWalkSteps serves GET /v1/walks/{walk_id}/steps: what happened at each
// step of a team walk, in the order the steps ended, while it runs and after.
// ?limit= (1..200, default 50), ?cursor= (the previous page's next_cursor).
func (s *Server) handleWalkSteps(w http.ResponseWriter, r *http.Request) {
	walkID, limit := r.PathValue("walk_id"), connector.DefaultWalkStepsPage
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > connector.MaxWalkStepsPage {
			writeJSONError(w, http.StatusBadRequest, "invalid_limit", fmt.Sprintf("limit must be an integer 1..%d", connector.MaxWalkStepsPage))
			return
		}
		limit = n
	}
	if s.store == nil {
		writeJSONError(w, http.StatusNotFound, "unknown_walk_id", "reading a walk's steps requires persistence (no store configured)")
		return
	}
	out, err := s.walkSteps(r.Context(), walkID, limit, r.URL.Query().Get("cursor"))
	var nf *store.ErrNotFound
	switch {
	case errors.Is(err, errWalkIDInvalid):
		writeJSONError(w, http.StatusBadRequest, "invalid_walk_id", err.Error())
	case errors.Is(err, errStepCursorInvalid):
		writeJSONError(w, http.StatusBadRequest, "invalid_cursor", err.Error())
	case errors.Is(err, connector.ErrAuditUnavailable):
		writeWalkOpenUnrecorded(w)
	case errors.As(err, &nf):
		// walkID passed validIdent, so it needs no quoting inside the message.
		writeJSONError(w, http.StatusNotFound, "unknown_walk_id", "no walk found for walk_id "+walkID)
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	default:
		writeJSON(w, http.StatusOK, out)
	}
}
