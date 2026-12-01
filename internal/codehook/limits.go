package codehook

import "github.com/denn-gubsky/loomcycle/internal/providers/codejs"

// hookLimitsProgram caps a code hook's one-call allocators (see
// codejs.Limits for why). Code hooks are always available, with no operator
// opt-in, so a hook body a tenant operator writes could otherwise use the
// memory of the whole process. The bounds sit far above anything a hook needs
// — its event and its decision are each at most 1 MiB of JSON — and far below
// what hurts: 1 Mi string code units, 64 Ki array elements, 1 MiB of buffer.
var hookLimitsProgram = codejs.LimitsProgram(codejs.Limits{
	Owner:       "a code hook",
	MaxString:   1 << 20,
	MaxElements: 1 << 16,
	MaxBytes:    1 << 20,
})
