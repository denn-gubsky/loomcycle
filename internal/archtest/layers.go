// Package archtest guards the import layering of this module (RFC EX Phase 0).
//
// It holds no production code. This file declares where every package sits;
// layers_test.go reads the real import graph with `go list` and fails on an
// import that points the wrong way. The point is to stop the graph from getting
// worse while RFC EX Phase 2 cuts the existing cycles: knownViolations lists
// today's wrong-way imports, and it may only shrink.
//
// The rules, applied to every non-test import between two packages of this
// module (_test.go files are not checked: they are not compiled into the
// package, so they cannot make it depend on anything):
//
//   - Every package belongs to the subsystem whose directory is the longest
//     prefix of its path, and to that subsystem's layer. A package no
//     subsystem covers fails the test, so a new package is placed on purpose.
//   - An import inside one subsystem is always allowed.
//   - An import into a LOWER layer is allowed.
//   - An import into the SAME layer is allowed only when the subsystem pair is
//     in allowedSideways. That set must stay acyclic: it records the intended
//     order inside a layer, and a cycle in it would permit exactly the
//     subsystem cycles this package exists to remove.
//   - Anything else — an import into a higher layer, or an unlisted sideways
//     one — fails, unless the exact package edge is in knownViolations. An
//     entry there that no longer matches a wrong-way import also fails, so the
//     Phase 2 change that removes an import deletes its entry in the same PR.
//
// Placement follows a package's role, not just its imports. When a package's
// role is low (config is schema) but it imports something high, it stays low
// and the edge is a known violation: moving it up would hide the problem Phase
// 2 has to fix. A subpackage gets its own subsystem only when its role differs
// from its parent's, and one whose role is higher than its parent's leaves the
// parent's directory: codehook runs hook bodies inside tool dispatch and needs
// the tools package, while hooks (the definitions and the webhook seam) does
// not. Modules follow directories, so inside hooks/ it would close a cycle
// through tools at directory granularity even with every package edge allowed.
//
// Test-support packages (storetest, credentialtest, mcptest, ...) follow the
// same rules as any other package. Every one of them is imported only by
// _test.go files today, but each ships in its subsystem's directory — and so in
// that subsystem's module once Phase 3 splits modules — so its imports form
// cycles exactly as production imports do (storetest's import of channels is
// the whole store↔channels cycle).
//
// The graph is read for the host GOOS/GOARCH. The in-module edges are identical
// on linux, darwin and windows today; should a build-tagged file ever add an
// edge on one platform only, CI's linux run is the authority.
//
// Modules (RFC FE). The graph covers every in-tree module: the root and each
// module the root go.mod replaces with a directory in the tree
// (scripts/ci/gomodules). Paths stay relative to the root module, so a
// package of a nested module is placed and checked like any other. Two rules
// apply on top of the layers:
//
//   - Every nested module is listed in exactly one layer's modules, and each of
//     its packages sits in that layer or below. A module's go.mod makes the
//     compiler refuse imports of anything it does not require, so a module
//     that never requires the root cannot sit above what imports it; the
//     declared layer says where it is meant to be, and this rule keeps it there.
//   - Every go.mod in the tree belongs to the root module, an in-tree module
//     or standaloneModules. A go.mod anywhere else would silently take its
//     directory out of the root module, and out of every tool that runs from
//     the root, so a module is wired or declared on purpose.
package archtest

// layer is one rung of the layering. subsystems are directories relative to the
// module root; each covers itself and every package below it that a longer
// listed directory does not cover. modules are the directories of the nested
// modules whose packages all sit in this layer or below.
type layer struct {
	name       string
	subsystems []string
	modules    []string
}

// layers is ordered from the bottom (index 0) up. An import may point down.
var layers = []layer{
	{
		// Leaf utilities: in-memory registries, codecs, guards, signers. They
		// import nothing in this module except another L0 package (see
		// allowedSideways). The root api package is the embedded OpenAPI
		// document and internal/embedded the config presets, bundles and
		// examples the binary embeds: data only. internal/authgate/jwtverify
		// (a JWS verifier over go-jose, importing only safego in this module) sits
		// here, apart from the gates, because credential verifies an OAuth
		// id_token with it and authgate builds on credential.
		name: "L0 utilities",
		subsystems: []string{
			"api",
			"internal/a2a/sign",
			// Sends an alarm over SMTP; knows no alarm.
			"internal/alertmail",
			"internal/audit",
			"internal/authgate/jwtverify",
			"internal/authz",
			"internal/awsauth",
			"internal/breakpoints",
			// The expression evaluator behind the Calc tool (RFC GY P1):
			// stdlib only, so the tool wrapper above it owns all I/O.
			"internal/calc",
			"internal/cancel",
			// Who may store code (RFC JF): the setting's values and the count its
			// default depends on; stdlib only. The report over the store is its
			// own subsystem, in L3.
			"internal/codeauthor",
			"internal/concurrency",
			// The conversion seam and its in-process runner (RFC GO): bytes in,
			// bytes out, over the extractors and the helper runner beside it.
			// The worker pool and dispatcher that implement it remotely sit
			// above.
			"internal/convert",
			"internal/cryptoops",
			"internal/decisionq",
			// Joins a run's streamed deltas into fewer stored events: it writes
			// through a function it is given and knows no store.
			"internal/deltabuf",
			"internal/dynvol",
			"internal/embedded",
			"internal/errkind",
			"internal/fence",
			"internal/files/extract",
			// How a kept file is named and typed (RFC GW P2): stdlib only, so
			// the inbox and the conversion and workspace workers share it.
			"internal/files/filenames",
			// OCR transcripts spliced into an extraction's Markdown (RFC FG):
			// stdlib only, so the core and a workspace worker splice alike.
			"internal/files/ocrsplice",
			// Documents written back into files (RFC GR): the render model and
			// its writers, pure over a tree the core builds.
			"internal/files/render",
			// An archive's walk under File op=unpack's bounds (RFC GW D34):
			// the core and a workspace worker's conversion child share it.
			"internal/files/unpack",
			// The bound on a ZIP's directory before archive/zip loads it:
			// stdlib only, shared by extract and unpack.
			"internal/files/zipdir",
			// A personal workspace worker's grant key (RFC GW P13): stdlib
			// only, so the dispatcher and the snapshot restore check build
			// it from one function.
			"internal/workerid",
			// The file tools' operations on a given root (RFC GW P1): stdlib
			// only, so a workspace worker runs them without the tools package.
			"internal/fsops",
			"internal/gitsource",
			// The help corpus embedded in the binary and its pure parsers (RFC
			// GL P4): data only, so config can validate {{help:<topic>}}
			// against the same files package help serves.
			"internal/help/builtin",
			"internal/hostenv",
			"internal/jsonkey",
			"internal/jsonpath",
			"internal/kms",
			"internal/logging",
			"internal/modelver",
			"internal/netguard",
			// Which host and origin an open-mode server answers for: stdlib
			// only, shared by the HTTP and gRPC guards.
			"internal/openmode",
			"internal/otel",
			"internal/procgroup",
			// The PCA fit + placement of embedding vectors (RFC FQ P2): stdlib
			// arithmetic. The document pass that reads vectors sits above.
			"internal/projection",
			"internal/promptinject",
			"internal/recipes",
			"internal/redact",
			"internal/retentionmode",
			"internal/runident",
			// The background-goroutine panic net: stdlib only, so any layer may
			// start its goroutines through it.
			"internal/safego",
			"internal/search",
			"internal/sigv1",
			"internal/skillmatch",
			// A script-and-stopword language guess over a text: stdlib only.
			"internal/lang",
			// The rebuild of an untrusted SVG from an allowlist (RFC IT): bytes
			// in, bytes out, stdlib only.
			"internal/svg",
			// The compiler of an SVG and a list of motions into a Lottie file
			// (RFC IT §4.6): bytes in, bytes out.
			"internal/lottie",
			// The finishing of a generated sound, arithmetic on samples.
			"internal/sound",
			// Frame writes to a client that may stop reading: stdlib only.
			"internal/streamwrite",
			// The same for a gRPC stream's messages: over gRPC, safego and
			// streamwrite only.
			"internal/streamwrite/grpcsend",
			// Text-to-speech pure helpers (Markdown normaliser, splitter, WAV
			// joiner, caps): stdlib only. The engine and the File tool sit above.
			"internal/speech",
			"internal/statepatch",
			"internal/steer",
			"internal/teamspec",
			// What a workspace program may call (RFC IO): the op tables, the
			// grant-name rule and the SQL statement classifier. Stdlib only,
			// so the agent grant in config and the run's dispatcher check
			// names alike.
			"internal/appgrant",
			// A workspace toolchain's name rule (RFC HH): stdlib only, so the
			// agent grant in config and the workspace worker, dispatcher and
			// tool check names alike.
			"internal/toolchainname",
			"internal/transcribe/helper",
			"internal/turncancel",
			// The link between the worker endpoint and the workers that
			// attach to it (RFC GW): targets, reconnects, TLS and flow
			// control, shared by every worker role. Over gRPC and safego
			// only; the roles that use it sit in L5.
			"internal/workerlink",
			// A workspace's channel prefix (RFC HL P2): stdlib only, so the
			// store's drop and the config layer's reserved names share it.
			"internal/wsspec",
			// FluidUI (RFC HM): the UI tree, its commands and the event check
			// (fluid), and the shell a surface's page is (fluid/shell, its
			// files embedded). Stdlib only, so the link's handler and the
			// Surface tool both check against it.
			"internal/fluid",
		},
		// RFC FE P2: the leaves internal/providers needs, as their own modules
		// so the module that requires them can be one too (P3).
		modules: []string{
			"internal/errkind",
			"internal/otel",
		},
	},
	{
		// The provider interface and its drivers, model resolution, and the
		// decision-model client (it asks a model typed questions through a
		// provider and imports nothing above L1; wiring it to lanes and
		// endpoints is internal/decisionbuild, in L5).
		name: "L1 providers",
		subsystems: []string{
			"internal/decision",
			"internal/providers",
			"internal/recall",
			"internal/resolve",
			// Estimates the tokens of a provider call cut off before its usage
			// report; the loop and the LLM gateway both charge budgets with it.
			"internal/usageest",
		},
		// RFC FE P3: the provider interface and every driver, requiring only
		// the L0 leaf modules errkind and otel.
		modules: []string{
			"internal/providers",
		},
	},
	{
		// Definitions: config, principals, credentials, and the content-
		// addressed Agent/Skill/MCPServer/hook definitions.
		name: "L2 schema",
		subsystems: []string{
			"internal/agents",
			"internal/auth",
			"internal/authgate",
			"internal/authguard",
			"internal/claudeimport",
			"internal/config",
			"internal/credential",
			"internal/hooks",
			"internal/mcp",
			"internal/skills",
		},
	},
	{
		// Persistence and the run state kept on it.
		name: "L3 storage",
		subsystems: []string{
			// Which rows of a transcript a retried model call voided (RFC JL).
			"internal/attempts",
			// The store-backed audit chain (RFC FZ Part E): signs, verifies
			// and prunes rows the store keeps. Package audit (the event and
			// the file sink) stays in L0 so everything may record to it.
			"internal/auditchain",
			// Finds attacks in the sign-in attempts authguard reports, from
			// rows every replica writes (RFC JB §4.2).
			"internal/authwatch",
			"internal/awaited",
			"internal/channels",
			"internal/codeauthor/stored",
			"internal/coord",
			"internal/heartbeat",
			"internal/limits",
			"internal/metrics",
			"internal/pause",
			"internal/runstate",
			"internal/snapshot",
			"internal/sqlmem",
			"internal/store",
			"internal/usage",
		},
	},
	{
		// Memory, documents and the services that read or erase across them.
		// There is no separate document or path package: both live in
		// internal/sqlmem (L3) and the Document/Path tools (L5).
		name: "L4 memory",
		subsystems: []string{
			"internal/aclres",
			"internal/changesub",
			"internal/directory",
			"internal/docremote",
			"internal/erasure",
			// What in the store still needs the previous LOOMCYCLE_SECRET_KEY
			// (RFC JE), counted across every tenant.
			"internal/keyrotation",
			"internal/memory",
			"internal/retention",
			// A person's verified sign-in address, picked from the store's
			// identity rows (RFC ID): the Git tool's commit author and the
			// OIDC email claim share it.
			"internal/useraddr",
			// What a caller may see of a walk somebody else started (RFC JQ):
			// the ownership rule plus the rules on the walk's labels, over the
			// store's rows. The connector and both transports ask it.
			"internal/walkaccess",
		},
	},
	{
		// The agent loop, tools, and everything that drives a run.
		name: "L5 runtime",
		subsystems: []string{
			"internal/a2a",
			"internal/capabilities",
			"internal/channelhooks",
			// A top-level run's channel listening (RFC HL): reads the store's
			// per-subscriber cursors and offers deliveries to the steer queue.
			"internal/channellisten",
			"internal/clienttools",
			"internal/codehook",
			"internal/connector",
			"internal/contextplugin",
			// The conversion worker pool (RFC GO): the dispatcher the core
			// hands conversions to, the worker that runs them, and the
			// supervisor of local workers. Above the convert seam it serves.
			"internal/conversion",
			"internal/decisionbuild",
			"internal/errclassify",
			// A FluidUI surface's channel feeds (RFC HR P2): reads channels
			// from the store and writes the surface's data back; the Surface
			// tool declares feeds through it.
			"internal/fluidfeed",
			// The effects a run or a member sends to a surface's open pages
			// (RFC IR §11), over the coordinator to the other replicas.
			"internal/fluideffects",
			"internal/help",
			// What an on_complete hook hands on of a finished run (RFC HR
			// P2): reads the run from the store, shared by the scheduler and
			// the webhook receiver.
			"internal/hookresult",
			"internal/lanegate",
			"internal/lookup",
			"internal/loop",
			// A tenant's model configuration (RFC IU): the stored layers
			// merged over the operator's config, which the run paths resolve
			// against.
			"internal/modelconfig",
			"internal/providerbuild",
			"internal/runner",
			"internal/scheduler",
			"internal/teamgraph",
			"internal/teamrun",
			// A tenant's own trace export: the policy checks and the replica's
			// pipelines kept in step with the stored rows.
			"internal/tenanttelemetry",
			"internal/throughput",
			"internal/tools",
			"internal/tools/builtin",
			// OCR / speech-to-text substrate: a runtime subroutine the File
			// tool drives; its engines will call providers and lanes.
			"internal/transcribe",
			// Outbound webhooks (RFC HX): one attempt at a stored
			// definition, with its credentials, which the Webhook tool drives.
			"internal/webhookout",
			"internal/wiring",
			// Workspace workers (RFC GW): the protocol's shared names, the
			// core's dispatcher and the worker role. Above the store and the
			// auth decision the dispatcher reads.
			"internal/workspace",
			// The contract a workspace's declared channels are held to (RFC
			// HL P2): pure rules over the store's declaration, shared by the
			// Workspace and Channel tools and the link's handler.
			"internal/workspacelink",
		},
	},
	{
		// Transports and the CLI.
		name: "L6 surfaces",
		subsystems: []string{
			"internal/api",
			"internal/cli",
			"internal/webui",
		},
	},
	{
		name: "L7 entry",
		subsystems: []string{
			"cmd/loomcycle",
		},
	},
	{
		// Benchmarks, CI helpers, load tests and this package: nothing imports
		// them, and they may import anything.
		name: "L8 tooling",
		subsystems: []string{
			"bench",
			"internal/archtest",
			"scripts",
			"test",
		},
	},
}

// subsystemEdge is an import permission between two subsystems of one layer.
type subsystemEdge struct {
	from, to string
}

// allowedSideways is the intended order inside each layer. Adding a pair is a
// design decision, so it belongs in review; the test refuses a pair that would
// close a cycle.
var allowedSideways = []subsystemEdge{
	// L0
	// safego (the goroutine panic net) imports nothing in this module, so
	// any L0 package may start its goroutines through it.
	{"internal/authgate/jwtverify", "internal/safego"},
	{"internal/concurrency", "internal/safego"},
	{"internal/convert", "internal/files/extract"},
	{"internal/convert", "internal/files/render"},
	{"internal/convert", "internal/files/unpack"},
	{"internal/deltabuf", "internal/safego"},
	{"internal/files/extract", "internal/files/zipdir"},
	{"internal/files/unpack", "internal/files/extract"},
	{"internal/files/unpack", "internal/files/filenames"},
	{"internal/files/unpack", "internal/files/zipdir"},
	// gitsource/rootbilly opens a repository through the file tools'
	// verified walk, so the Git tool and a workspace worker (RFC GW P11)
	// confine go-git alike; fsops knows nothing of git.
	{"internal/gitsource", "internal/fsops"},
	{"internal/convert", "internal/transcribe/helper"},
	// fluid/media keeps an SVG only as svg's rebuild of it (RFC IT §4.5).
	{"internal/fluid", "internal/svg"},
	{"internal/kms", "internal/awsauth"},
	// lottie animates only svg's rebuild of a drawing (RFC IT §4.6).
	{"internal/lottie", "internal/svg"},
	{"internal/sound", "internal/speech"},
	{"internal/logging", "internal/redact"},
	{"internal/projection", "internal/safego"},
	{"internal/streamwrite/grpcsend", "internal/safego"},
	{"internal/streamwrite/grpcsend", "internal/streamwrite"},
	{"internal/transcribe/helper", "internal/hostenv"},
	{"internal/transcribe/helper", "internal/procgroup"},
	{"internal/workerlink", "internal/safego"},

	// L1
	{"internal/decision", "internal/providers"},
	{"internal/recall", "internal/providers"},
	{"internal/usageest", "internal/providers"},

	// L2
	{"internal/agents", "internal/hooks"},
	{"internal/authgate", "internal/auth"},
	{"internal/authgate", "internal/config"},
	{"internal/authgate", "internal/credential"},
	{"internal/authguard", "internal/auth"},
	{"internal/config", "internal/agents"},
	{"internal/config", "internal/auth"},
	{"internal/config", "internal/credential"},
	{"internal/config", "internal/hooks"},
	{"internal/hooks", "internal/credential"},

	// L3: store is the base of the layer; coord sits on it, and the run-state
	// services sit on both.
	{"internal/attempts", "internal/store"},
	{"internal/auditchain", "internal/store"},
	{"internal/authwatch", "internal/store"},
	{"internal/awaited", "internal/store"},
	{"internal/channels", "internal/coord"},
	{"internal/channels", "internal/store"},
	{"internal/codeauthor/stored", "internal/store"},
	{"internal/coord", "internal/store"},
	{"internal/heartbeat", "internal/store"},
	{"internal/limits", "internal/store"},
	{"internal/metrics", "internal/store"},
	{"internal/pause", "internal/coord"},
	{"internal/pause", "internal/store"},
	{"internal/runstate", "internal/coord"},
	{"internal/runstate", "internal/store"},
	{"internal/snapshot", "internal/codeauthor/stored"},
	{"internal/snapshot", "internal/limits"},
	{"internal/snapshot", "internal/sqlmem"},
	{"internal/snapshot", "internal/store"},
	{"internal/usage", "internal/store"},

	// L4
	{"internal/retention", "internal/memory"},

	// L5: tools defines the tool interface; loop runs it; runner and connector
	// drive the loop; tools/builtin and the run-level services sit on top.
	{"internal/a2a", "internal/connector"},
	{"internal/a2a", "internal/loop"},
	{"internal/a2a", "internal/runner"},
	{"internal/channelhooks", "internal/tools"},
	{"internal/clienttools", "internal/tools"},
	{"internal/codehook", "internal/tools"},
	{"internal/connector", "internal/loop"},
	{"internal/connector", "internal/modelconfig"},
	{"internal/connector", "internal/runner"},
	{"internal/connector", "internal/tools"},
	{"internal/decisionbuild", "internal/lanegate"},
	{"internal/decisionbuild", "internal/providerbuild"},
	{"internal/errclassify", "internal/modelconfig"},
	{"internal/errclassify", "internal/runner"},
	{"internal/errclassify", "internal/tools"},
	{"internal/lanegate", "internal/teamrun"},
	{"internal/loop", "internal/contextplugin"},
	{"internal/loop", "internal/tools"},
	{"internal/runner", "internal/loop"},
	{"internal/scheduler", "internal/errclassify"},
	{"internal/scheduler", "internal/hookresult"},
	{"internal/scheduler", "internal/lanegate"},
	{"internal/scheduler", "internal/loop"},
	{"internal/scheduler", "internal/modelconfig"},
	{"internal/scheduler", "internal/runner"},
	{"internal/teamrun", "internal/teamgraph"},
	{"internal/tools", "internal/lookup"},
	{"internal/tools/builtin", "internal/capabilities"},
	{"internal/tools/builtin", "internal/connector"},
	{"internal/tools/builtin", "internal/errclassify"},
	{"internal/tools/builtin", "internal/fluidfeed"},
	{"internal/tools/builtin", "internal/fluideffects"},
	{"internal/tools/builtin", "internal/help"},
	{"internal/tools/builtin", "internal/lanegate"},
	{"internal/tools/builtin", "internal/lookup"},
	{"internal/tools/builtin", "internal/loop"},
	{"internal/tools/builtin", "internal/teamgraph"},
	{"internal/tools/builtin", "internal/teamrun"},
	{"internal/tools/builtin", "internal/throughput"},
	{"internal/tools/builtin", "internal/tools"},
	// The File tool drives OCR (RFC FG): it cuts, reserves and records while
	// an engine makes one call. transcribe imports nothing of tools.
	{"internal/tools/builtin", "internal/transcribe"},
	// The Webhook tool sends through webhookout, which imports nothing of
	// tools.
	{"internal/tools/builtin", "internal/webhookout"},
	// The Workspace tool (RFC GW) opens and uses workspaces through the
	// core's bookkeeping and dispatcher; nothing in workspace imports tools.
	{"internal/tools/builtin", "internal/workspace"},
	// The Workspace tool checks a declaration of channels before it is
	// written, and the Channel tool an agent's publish on a declared
	// channel (RFC HL P2); workspacelink imports nothing of tools.
	{"internal/tools/builtin", "internal/workspacelink"},
	// A workspace worker converts its workspaces' files in a conversion
	// child it supervises (RFC GW D34); conversion knows nothing of
	// workspaces.
	{"internal/workspace", "internal/conversion"},
	{"internal/wiring", "internal/lanegate"},
	{"internal/wiring", "internal/providerbuild"},

	// L6
	{"internal/api", "internal/webui"},
}

// standaloneModules are directories holding a go.mod the root module does not
// replace: separate builds that ship on their own and are not part of the
// binary. They are outside the layering. None today: deploy/builder, the
// loomcycle-builder image, was removed in v1.172.0 (RFC GW P15). An entry
// here also needs its own rows in security.yml and codeql.yml.
var standaloneModules = []string{}

// knownViolation is one wrong-way import that exists today, as an exact
// package edge (paths relative to the module root).
type knownViolation struct {
	from, to string
	cut      string
}

// knownViolations only shrinks, and RFC EX Phase 2 emptied it. A new wrong-way
// import is fixed, not added here: the list recorded the imports that already
// pointed the wrong way when this guard arrived, and the test fails on an
// entry that no longer matches, so each cut deleted its own.
var knownViolations = []knownViolation{}
