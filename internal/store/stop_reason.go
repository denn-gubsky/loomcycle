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
