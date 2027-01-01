package runident

import "fmt"

// MaxCallerFieldBytes bounds each caller-owned field of a ParentContext.
const MaxCallerFieldBytes = 256

// MergeCallerFields returns the caller-owned fields of a walk started with own
// inside a run that carries inherited, and nothing else of either: the
// runtime-owned fields are left out, as on every other start. Nil when none is
// set.
//
// A field the outer run carries may be repeated or, where it is empty, filled,
// but not changed: op=run's input inside a run comes from a model, and a model
// must not book its spend under another project.
func MergeCallerFields(inherited, own *ParentContext) (*ParentContext, error) {
	if inherited == nil {
		inherited = &ParentContext{}
	}
	if own == nil {
		own = &ParentContext{}
	}
	out := &ParentContext{}
	for _, f := range []struct {
		name     string
		was, now string
		to       *string
	}{
		{"root_agent_run_id", inherited.RootAgentRunID, own.RootAgentRunID, &out.RootAgentRunID},
		{"function_key", inherited.FunctionKey, own.FunctionKey, &out.FunctionKey},
		{"tier_at_run", inherited.TierAtRun, own.TierAtRun, &out.TierAtRun},
	} {
		switch {
		case len(f.now) > MaxCallerFieldBytes:
			return nil, fmt.Errorf("parent_context.%s exceeds %d bytes", f.name, MaxCallerFieldBytes)
		case f.now == "":
			*f.to = f.was
		case f.was != "" && f.was != f.now:
			return nil, fmt.Errorf("parent_context.%s is set by the run this walk is started in and cannot be changed", f.name)
		default:
			*f.to = f.now
		}
	}
	if out.IsZero() {
		return nil, nil
	}
	return out, nil
}
