package store

import "regexp"

// stopReasonRe is what a stop reason from the runtime's own list looks like.
var stopReasonRe = regexp.MustCompile(`^[a-z0-9_]{1,48}$`)

// SafeStopReason is a run's stop reason without what a person typed: a cancel
// can carry a reason in free text, which reads as "other".
func SafeStopReason(s string) string {
	if s == "" || stopReasonRe.MatchString(s) {
		return s
	}
	return "other"
}

// WithheldStopReason is the stop reason shown to a reader who may not see what
// was said in the run. Only a cancel carries a reason somebody typed, and one
// typed as a single word looks like the runtime's own, so a cancelled run says
// no more than that.
func WithheldStopReason(status RunStatus, s string) string {
	if status == RunCancelled {
		return string(RunCancelled)
	}
	return SafeStopReason(s)
}
