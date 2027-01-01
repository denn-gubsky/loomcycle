package sqlmem

// For the tests in package sqlmem_test, which cover a consumer of this package
// that imports it (internal/retention).
var (
	PgTestManager = pgTestManager
	AgentKey      = agentKey
)
