package auth

import "strings"

// ReservedSubjectPrefix starts every name the runtime records as its own
// publisher or user: _system (the runtime and the runs it starts), _admin
// (the legacy token), _operator (open mode), _team (a team walk) and the
// workspace application's ids (wsspec). A caller-chosen subject with this
// prefix would be recorded, and named to a listening agent, as the runtime.
const ReservedSubjectPrefix = "_"

// IsReservedSubject reports whether s may not be the subject of a minted
// token or a declared principal. It is checked where a caller chooses the
// subject (token create, config principals), never at sign-in: a token
// stored before the rule keeps working, and the boot names it.
func IsReservedSubject(s string) bool {
	return strings.HasPrefix(s, ReservedSubjectPrefix)
}
