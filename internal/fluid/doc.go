// Package fluid is FluidUI's model (RFC HM): the UI tree an agent sends to a
// surface, the commands that change it, and the checks the core runs on what
// the surface's shell publishes back.
//
// The agent never reads the page to learn what the person did. It receives
// events the shell publishes on the surface's workspace channels (RFC HL),
// and the core checks each one against the tree the agent last sent: an
// event must name a node of the tree, an event that node declares, on the
// channel its wake flag selects, with a value of the node's type. A process
// in the workspace can publish as the shell does, so this check is what
// keeps a forged event to what a real click could say.
//
// The package does no I/O: it parses, applies and checks.
package fluid
