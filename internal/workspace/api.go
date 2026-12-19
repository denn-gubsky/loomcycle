package workspace

// What the two ends of the Api stream agree on (RFC IO §4.1, §4.2, §4.7): a
// workspace program's calls on its app address, carried by its worker to the
// core.

// ApiURLEnv names the variable a workspace's processes find their app
// address in: its commands, servers and kernels, and only those an op with
// OpStart.api started.
const ApiURLEnv = "LOOMCYCLE_API_URL"

// The calls the app address takes: POST <address>/v1/call and GET
// <address>/v1/self.
const (
	ApiCallCall = "call"
	ApiCallSelf = "self"
)

// The paths of those calls below the address's secret.
const (
	ApiPathCall = "v1/call"
	ApiPathSelf = "v1/self"
)

// Bounds on one call, either way (RFC IO §4.7). A request is a tool's input
// of at most 1 MiB in an envelope ({"tool", "input"}); an answer is the
// tool's result of at most 8 MiB in an envelope. Each envelope has room
// past its content, and the tighter bounds are the core's to apply.
const (
	ApiMaxRequestBytes = 1<<20 + 64<<10
	ApiMaxAnswerBytes  = 8<<20 + 64<<10
)

// ApiMaxInFlight bounds the calls one workspace's address carries at once at
// the worker. The core bounds a binding's concurrent calls lower (4); this
// keeps a program from holding more streams than that bound can use.
const ApiMaxInFlight = 16

// ApiMaxCallsPerS bounds the calls one workspace's address carries to the
// core, a bucket of as many, refilled per second: what a program can make
// the core read (its row, the run, the replicas) before any binding's own
// rate is spent, a refused call included. Above config.MaxAppRatePerS
// (100), so a binding's granted rate is never cut by it.
const ApiMaxCallsPerS = 120
