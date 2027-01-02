package connector

import (
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// What WalkSteps.Recorded says about a walk's record of its steps.
const (
	// StepsFull: every step is there. In a walk that still runs, so far.
	StepsFull = "full"
	// StepsPartial: a step has no recorded end, because its server died or the
	// write failed. It is listed with the outcome StepUnfinished.
	StepsPartial = "partial"
	// StepsNone: the walk ran on a server that kept no steps.
	StepsNone = "none"
)

// The outcomes of a step whose end is not recorded, beside those of
// providers.TeamStepInfo.
const (
	StepRunning    = "running"
	StepUnfinished = "unfinished"
)

// WalkSteps is one page of a team walk's steps (RFC JT), in the order they
// ended.
type WalkSteps struct {
	WalkID string `json:"walk_id"`
	Status string `json:"status"`
	// Terminal is the end state the walk reached, empty until it did.
	Terminal   string     `json:"terminal,omitempty"`
	Recorded   string     `json:"recorded"`
	Steps      []WalkStep `json:"steps"`
	NextCursor string     `json:"next_cursor"`
	// Content is "withheld" when the answers and error texts were left out.
	Content string `json:"content,omitempty"`
}

// WalkStep is one step: its record, and the runs it started.
type WalkStep struct {
	providers.TeamStepInfo
	// EndedAt replaces the record's: absent while the step has no end.
	EndedAt string `json:"ended_at,omitempty"`
	// Decision is a decision state's answer, the object team_decision carries.
	Decision json.RawMessage `json:"decision,omitempty"`
	// Members are the runs the walk started for this visit, oldest first. The
	// runs those started are not among them.
	Members          []WalkStepMember `json:"members,omitempty"`
	MembersTruncated bool             `json:"members_truncated,omitempty"`
}

// WalkStepMember is one run a step started.
type WalkStepMember struct {
	RunID  string `json:"run_id"`
	Agent  string `json:"agent"`
	Status string `json:"status"`
	// Answer is the run's final text, cut to a size when AnswerTruncated.
	Answer          string `json:"answer,omitempty"`
	AnswerTruncated bool   `json:"answer_truncated"`
}
