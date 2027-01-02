package connector

import (
	"encoding/json"
	"errors"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// Page bounds of a read of a walk's steps.
const (
	DefaultWalkStepsPage = 50
	MaxWalkStepsPage     = 200
)

// ErrInvalidWalkSteps is a read of a walk's steps with a malformed argument.
// Transports map it to their bad-request answer.
var ErrInvalidWalkSteps = errors.New("invalid walk steps request")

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
	// ByWithheld: this reader is not told who gave the verdicts. Without it a
	// verdict with no By is one whose author is not known.
	ByWithheld bool `json:"by_withheld,omitempty"`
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
	// Verdicts are the rulings on the run's answers, oldest first. An answer
	// that was sent back is not Answer: that is the last one.
	Verdicts []WalkStepVerdict `json:"verdicts,omitempty"`
}

// WalkStepVerdict is how one hold of a member for review ended.
type WalkStepVerdict struct {
	Verdict string `json:"verdict"`
	Round   int    `json:"round"`
	At      string `json:"at"`
	// By is the subject of the person who ruled. ByTenant is their tenant when
	// it is not the walk's.
	By       string `json:"by,omitempty"`
	ByTenant string `json:"by_tenant,omitempty"`
	// Feedback is what a sent_back verdict asked for, cut as an answer is.
	Feedback          string `json:"feedback,omitempty"`
	FeedbackTruncated bool   `json:"feedback_truncated,omitempty"`
}
