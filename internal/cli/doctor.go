package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/awsauth"
	"github.com/denn-gubsky/loomcycle/internal/codeauthor"
	"github.com/denn-gubsky/loomcycle/internal/codeauthor/stored"
	"github.com/denn-gubsky/loomcycle/internal/config"
)

// RunDoctor runs a sequence of health checks against the operator's
// loomcycle configuration + environment. Designed to be the first
// thing a frustrated operator runs when something doesn't work.
//
// Checks (in order):
//
//  1. Config file discoverable (./loomcycle.yaml → XDG → ~/.config)
//  2. Config parses cleanly
//  3. LOOMCYCLE_AUTH_TOKEN set (WARN when empty — the server boots
//     but every /v1/* request is allowed unauthenticated), and, when it
//     is empty, whether a listener binds beyond loopback (WARN — the
//     server refuses that boot unless the store holds an admin token or
//     LOOMCYCLE_ALLOW_OPEN_MODE=1); and where the operator-token pepper
//     comes from
//  4. Per-configured provider: API-key env var set
//  5. Storage backend reachable (sqlite path writable; postgres DSN
//     non-empty)
//  6. HTTP listen address bindable (try-listen-then-close)
//
// Returns 0 when no check FAILed, 1 otherwise. WARNs don't fail the
// overall run.
//
// v0.11.1 scope: env-var + writability checks only. Per-provider
// network probes (Provider.Probe) require constructing the full
// provider registry and would slow the command to network latency;
// deferred to v0.11.2+ when that wiring is extracted.
func RunDoctor(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPaths := configFlag(fs, "path to a config YAML, as the server is given it (repeatable, layered in the order given; default: the server's auto-discovery)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: loomcycle doctor [--config <path> ...]")
		fmt.Fprintln(stderr)
		fmt.Fprintln(stderr, "Runs 6 health checks against the operator's config + environment.")
		fmt.Fprintln(stderr, "Prints PASS/WARN/FAIL per check; exits 0 on clean, 1 on any FAIL.")
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}

	fmt.Fprintln(stdout, "loomcycle doctor — system health check")
	fmt.Fprintln(stdout)

	r := &doctorRun{stdout: stdout}

	// The stack the server would assemble: presets, the config dir, the named
	// file or the auto-discovered one. A deployment with no single
	// loomcycle.yaml (presets and a config dir) is found here as it is at boot.
	stack, err := assembleForCLI(*cfgPaths...)
	if err != nil {
		r.fail("Config found", strings.ReplaceAll(strings.TrimSpace(err.Error()), "\n", " "))
		fmt.Fprintln(stdout)
		fmt.Fprintln(stdout, r.summary())
		return 1
	}
	r.pass("Config found", describeStack(stack))

	cfg, err := loadConfigForDoctor(*cfgPaths)
	if err != nil {
		r.fail("Config parses", err.Error())
		reportRemoved(r, err)
		fmt.Fprintln(stdout)
		fmt.Fprintln(stdout, r.summary())
		return 1
	}
	r.pass("Config parses", "")

	// The assembly loaded <configdir>/auth.env (set-if-unset) as the server
	// does, so the token check below sees what `loomcycle` will see: after
	// `init --with-token` the server runs authed off the persisted token.
	tokenFromFile := stack.AuthEnvVars > 0 && os.Getenv("LOOMCYCLE_AUTH_TOKEN") != ""

	// Declared principals turn auth on as the legacy secret does, inert ones
	// included (the server's own rule, config.DeclaresPrincipals).
	principals := cfg.DeclaredPrincipals()
	legacySet := os.Getenv("LOOMCYCLE_AUTH_TOKEN") != ""
	switch {
	case !legacySet && principals > 0 && cfg.LoginPrincipals() == 0:
		r.warn("Authentication", fmt.Sprintf("on, but all %d config principal(s) are inert (token_env unset): no principal can log in, so every request gets 401 unless the store holds an operator token. Set the token_env values or LOOMCYCLE_AUTH_TOKEN", principals))
	case !legacySet && principals > 0:
		r.pass("Authentication", fmt.Sprintf("on — %d config principal(s) declared; LOOMCYCLE_AUTH_TOKEN not set", principals))
	case !legacySet:
		r.warn("LOOMCYCLE_AUTH_TOKEN set", "empty; every /v1/* request will be allowed unauthenticated")
	case tokenFromFile:
		r.pass("LOOMCYCLE_AUTH_TOKEN set", "loaded from auth.env (init --with-token)")
	default:
		r.pass("LOOMCYCLE_AUTH_TOKEN set", "")
	}
	// Without the legacy secret or a principal the server is in open mode
	// unless the store holds an admin operator token, which doctor does not
	// open — so this is a WARN naming the boot refusal, not a FAIL.
	if !legacySet && principals == 0 {
		if public := cfg.NonLoopbackListeners(); len(public) > 0 {
			on := strings.Join(public, ", ")
			if cfg.AllowOpenMode() {
				r.warn("Open mode", fmt.Sprintf(
					"LOOMCYCLE_ALLOW_OPEN_MODE=1: unless the store holds an admin operator token, every route on %s is served unauthenticated. Set LOOMCYCLE_AUTH_TOKEN or declare a principal to require a bearer", on))
			} else {
				r.warn("Open mode", fmt.Sprintf(
					"%s binds beyond loopback with no LOOMCYCLE_AUTH_TOKEN and no config principal: the server refuses to start unless the store holds an admin operator token. Set LOOMCYCLE_AUTH_TOKEN, declare a principal, bind to 127.0.0.1, or set LOOMCYCLE_ALLOW_OPEN_MODE=1", on))
			}
		}
	}

	// A hand-set secret short enough to guess: the server refuses to start with
	// one on a listener beyond loopback (config.Config.ShortSecretRefusal), so that is a FAIL.
	public := cfg.NonLoopbackListeners()
	for _, name := range cfg.ShortAuthSecrets() {
		if len(public) > 0 && !cfg.AllowShortSecrets() {
			r.fail("Secret length", fmt.Sprintf("%s is shorter than %d characters and %s binds beyond loopback: the server refuses to start. Replace it with `openssl rand -hex 32`, bind to 127.0.0.1, or set LOOMCYCLE_ALLOW_SHORT_SECRETS=1", name, config.MinHandSetSecretLen, strings.Join(public, ", ")))
			continue
		}
		r.warn("Secret length", fmt.Sprintf("%s is shorter than %d characters, which can be guessed on a server others can reach. Use a minted token: `openssl rand -hex 32`", name, config.MinHandSetSecretLen))
	}

	if w := cfg.ProxyThrottleWarning(); w != "" {
		r.warn("Reverse proxy", strings.TrimPrefix(w, "auth: "))
	}

	checkTokenPepper(r, cfg, legacySet || principals > 0)

	providers := providerListFromConfig(cfg)
	if len(providers) == 0 {
		msg := "none configured in provider_priority or per-agent providers"
		// A short config holds no routing of its own: it relies on a preset,
		// selected by the file's `presets:` or by the environment.
		if len(stack.Presets) == 0 {
			msg += "; no preset is selected: add `presets: [personal]` (or server, or your own list) at the top of your loomcycle.yaml, or set LOOMCYCLE_PRESETS, to layer the model routing and the agents"
		}
		r.warn("Providers", msg)
	}
	awsProviders := cfg.AWSAuthProviders()
	var keyed []string // the providers this environment can call
	for _, p := range providers {
		if _, ok := awsProviders[p]; ok {
			continue // checked below, by its AWS identity
		}
		// RFC BF — prefer the config-declared api_key_env for this id (so a
		// 3rd-party `providers:` entry's key var is checked). loadLayeredConfig
		// prepends the embedded default-providers layer (unless
		// LOOMCYCLE_NO_DEFAULT_PROVIDERS=1), so cfg.Providers carries the built-ins
		// with their canonical key vars. The providerEnvVarName fallback covers the
		// opt-out case (no default layer → empty cfg.Providers) and keeps the
		// built-in checks byte-identical there.
		envVar := cfg.ProviderAPIKeyEnv(p)
		if envVar == "" {
			envVar = providerEnvVarName(p)
		}
		if envVar == "" {
			r.pass(fmt.Sprintf("Provider %s", p), "no API key required (local provider)")
			continue
		}
		if os.Getenv(envVar) == "" {
			r.warn(fmt.Sprintf("Provider %s", p), fmt.Sprintf("%s not set", envVar))
		} else {
			r.pass(fmt.Sprintf("Provider %s", p), fmt.Sprintf("%s set", envVar))
			keyed = append(keyed, p)
		}
	}

	checkKeyExchange(r, cfg, keyed)
	checkAWSProviders(r, cfg)
	checkEmbedder(r, cfg)
	checkEdgeGates(r, cfg)

	storageDetail, storageOK := checkStorageBackend(cfg)
	if storageOK {
		r.pass("Storage backend", storageDetail)
	} else {
		r.fail("Storage backend", storageDetail)
	}
	checkSecretFileModes(r, cfg, stack)
	checkCryptoKeys(r, cfg)
	checkCodeAuthoring(r, cfg)

	// Beyond counting crypto keys doctor asks the database nothing, so it does
	// not see the grant; on a Postgres store with several principals it says what
	// to check (the running server's /healthz reports it when missing).
	if cfg.StorageBackend() == "postgres" && cfg.DeclaredPrincipals() > 1 {
		r.warn("SQL Memory temp_file_limit", "several principals on Postgres: check that the SQL Memory admin role holds GRANT SET ON PARAMETER temp_file_limit (Postgres 15+); without it one tenant's spilled sorts can fill the database server's disk. The running server reports a missing grant in /healthz warnings")
	}

	listenAddr := configListenAddr(cfg)
	if err := checkPortBindable(listenAddr); err != nil {
		if isAddrInUse(err) {
			// A runtime (likely loomcycle itself) already owns this
			// address. That's not a config error — but it's the moment to
			// flag the single-runtime invariant (RFC R): don't start a
			// SECOND runtime against the same state. To add an MCP surface,
			// run a thin client instead of another runtime.
			r.warn("Listen address", fmt.Sprintf(
				"%s already in use — a runtime may already own this state. Don't start a second runtime against the same data; to add an MCP surface run `loomcycle mcp --upstream <runtime-url>` (single-runtime invariant). If this IS your running server, ignore.",
				listenAddr))
		} else {
			r.fail("Listen address", fmt.Sprintf("%s not bindable: %v", listenAddr, err))
		}
	} else {
		r.pass("Listen address", fmt.Sprintf("%s (bindable)", listenAddr))
	}

	checkWorkspaces(r, cfg)

	// Agent capability gates. doctor inspected no agents at all before this,
	// so the most common "why is my agent not doing that" — a tool granted with
	// no gate behind it — went unmentioned by the command an operator runs
	// precisely to be told what is wrong.
	//
	// A denied grant is a WARN, never a FAIL: many agents hold Memory for its
	// non-scoped ops, and failing the config over a pattern that is often
	// deliberate would make doctor something people stop running.
	r.pass("Removed", "nothing "+config.RemovedIn+" removed is named in the config")

	if warns := cfg.ConfigWarnings(); len(warns) > 0 {
		for _, w := range warns {
			r.warn("Config advisory", w)
		}
	} else {
		r.pass("Config advisories", "none — every granted tool has a gate behind it")
	}

	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, r.summary())

	if r.failCount > 0 {
		return 1
	}
	return 0
}

// reportRemoved lists, under "Removed", each use of what v1.172.0 removed
// (RFC GW P15) that stopped the load: the Bash tool, Bashbox,
// shell_credentials and their variables. A config naming one does not load,
// so the server's own error is the source; each of its lines that links the
// migration guide is one item, said with its replacement and never a value.
func reportRemoved(r *doctorRun, loadErr error) {
	for _, line := range strings.Split(loadErr.Error(), " | ") {
		if !strings.Contains(line, config.MigrationGuide) {
			continue
		}
		// The first item carries the error's lead-in (the retired-variable
		// refusal's or the removed-use refusal's); drop it.
		for _, lead := range []string{"then remove its line: ", "then start again: "} {
			if i := strings.LastIndex(line, lead); i >= 0 {
				line = line[i+len(lead):]
			}
		}
		r.fail("Removed", strings.TrimSpace(line))
	}
}

// checkWorkspaces reports workspace.mode (RFC GW) and the agents whose
// workspace grant is inert. doctor runs without the server, so it reports the
// configuration only: which workers are attached is the running server's
// to say (the loomcycle_workspace_workers metric, or its log).
func checkWorkspaces(r *doctorRun, cfg configForDoctor) {
	ws := cfg.Workspaces()
	const live = "doctor reads the configuration only; the attached workers are the running server's loomcycle_workspace_workers metric"
	switch ws.Mode {
	case config.WorkspaceModeOff:
		r.pass("Workspaces", "workspace.mode off — no workspaces are served")
	case config.WorkspaceModeLocal:
		r.warn("Workspaces", fmt.Sprintf("workspace.mode local — the runtime starts one workspace worker as its child, serving tenant %q (%s) from %s. "+
			"Its host engine runs agents' commands as the runtime's own user with no isolation: a command can read the data directory, "+
			"the secrets files and the runtime's environment, provider keys included. Use it only on a machine where the agents are trusted. %s",
			ws.LocalTenant, ws.LocalTenantWhy, ws.LocalRoot, live))
	case config.WorkspaceModeLocalRemote:
		r.warn("Workspaces", fmt.Sprintf("workspace.mode local+remote — a local worker serving tenant %q (%s) from %s, and workers of their own on %s. "+
			"The local worker's host engine runs commands as the runtime's own user with no isolation. %s", ws.LocalTenant, ws.LocalTenantWhy, ws.LocalRoot, ws.Endpoint, live))
	default:
		r.pass("Workspaces", fmt.Sprintf("workspace.mode %s — workers attach on %s with a workers:attach token; %s", ws.Mode, ws.Endpoint, live))
	}
	switch {
	case ws.Mode != config.WorkspaceModeLocal && ws.Mode != config.WorkspaceModeLocalRemote:
	case ws.LocalShared:
		who := "one principal signs in today, and every principal added later will share it"
		if ws.SharedReason != "" {
			who = ws.SharedReason + ": every principal shares it"
		}
		r.warn("Workspaces", fmt.Sprintf("workspace.local_shared: true — the local worker runs anyone's commands as the runtime's own user, "+
			"with its keys, config and store in reach; %s. Run commands on container-engine workers (workspace.mode remote) to separate them", who))
	default:
		r.pass("Workspaces", "a single principal signs in, so the local worker is accepted without workspace.local_shared; "+
			"the boot also counts the live operator tokens in the store and refuses a local worker when more than one principal can sign in")
	}
	if ws.PersonalWorkers {
		r.warn("Personal workers", fmt.Sprintf("workspace.personal_workers on — a user's own machine may attach on %s as a worker of that user's runs, "+
			"offering folders of its own (roots). The host engine is not a sandbox: an agent with workspace.roots and exec has what the user's shell has "+
			"in that folder and, by absolute path, beyond it. Grant roots only to agents a user would let work in their own files.", ws.Endpoint))
	}
	if len(ws.InertGrants) > 0 {
		r.warn("Workspace grants", fmt.Sprintf("%d %s with a workspace grant that allows nothing (Workspace not in tools, or workspace.mode off): %s",
			len(ws.InertGrants), plural(len(ws.InertGrants), "agent"), strings.Join(ws.InertGrants, ", ")))
	}
}

// doctorRun accumulates PASS/WARN/FAIL counts as the checks run and
// emits per-check lines to stdout.
type doctorRun struct {
	stdout     io.Writer
	passCount  int
	warnCount  int
	failCount  int
	labelWidth int
}

func (r *doctorRun) pass(label, detail string) {
	r.passCount++
	r.emit("PASS", label, detail)
}
func (r *doctorRun) warn(label, detail string) {
	r.warnCount++
	r.emit("WARN", label, detail)
}
func (r *doctorRun) fail(label, detail string) {
	r.failCount++
	r.emit("FAIL", label, detail)
}
func (r *doctorRun) emit(level, label, detail string) {
	if detail == "" {
		fmt.Fprintf(r.stdout, "[%s]  %s\n", level, label)
	} else {
		fmt.Fprintf(r.stdout, "[%s]  %-22s: %s\n", level, label, detail)
	}
}
func (r *doctorRun) summary() string {
	wPlural := plural(r.warnCount, "warning")
	fPlural := plural(r.failCount, "failure")
	return fmt.Sprintf("%d %s, %d %s.", r.warnCount, wPlural, r.failCount, fPlural)
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

// providerEnvVarName returns the canonical API-key env var for a
// provider id. Empty when the provider is local (ollama-local) and
// thus needs no key.
func providerEnvVarName(provider string) string {
	switch provider {
	case "anthropic":
		return "ANTHROPIC_API_KEY"
	case "openai":
		return "OPENAI_API_KEY"
	case "deepseek":
		return "DEEPSEEK_API_KEY"
	case "gemini":
		return "GEMINI_API_KEY"
	case "ollama":
		// Ollama Cloud — hosted via api.ollama.com — needs a key.
		return "OLLAMA_API_KEY"
	case "ollama-local":
		// Local instance; OLLAMA_BASE_URL controls reachability, no
		// key needed.
		return ""
	}
	return ""
}

// loadConfigForDoctor loads the server's stack for the --config values (none
// takes the auto-discovery). Kept as a seam so tests with a stubbed config
// implementation can plug in.
var loadConfigForDoctor = func(paths []string) (configForDoctor, error) {
	return loadConfigRealAdapter(paths)
}

// configForDoctor is a narrow interface over the bits of config.Config
// that doctor actually reads. Keeping it narrow lets future doctor
// tests stub a fake without dragging in the full Config type.
type configForDoctor interface {
	ProviderPriorityList() []string
	// AgentProviderHints returns every provider name mentioned on any
	// agent's per-agent `providers:` list OR `provider:` pin. Operators
	// often leave `provider_priority` empty and pin per-agent; doctor
	// needs to know about those to check the right env vars.
	AgentProviderHints() []string
	// UserTierProviderHints returns every provider name on any
	// `user_tiers.*.provider_priority` overlay. Same reason as
	// AgentProviderHints — overlays can introduce providers the
	// top-level list doesn't carry.
	UserTierProviderHints() []string
	// ProviderAPIKeyEnv returns the api_key_env declared for a provider id in the
	// `providers:` block (RFC BF P2a), or "" when the id isn't declared (then the
	// caller falls back to the hardcoded canonical name for a built-in).
	ProviderAPIKeyEnv(id string) string
	StorageBackend() string
	StoragePgDSN() string
	StorageDataDir() string
	ListenAddrValue() string
	// NonLoopbackListeners names each listener (HTTP, and gRPC when set) that
	// binds beyond loopback, as "ENV_VAR=addr".
	NonLoopbackListeners() []string
	// AllowOpenMode reports LOOMCYCLE_ALLOW_OPEN_MODE=1.
	AllowOpenMode() bool
	// AllowShortSecrets reports LOOMCYCLE_ALLOW_SHORT_SECRETS=1.
	AllowShortSecrets() bool
	// DeclaredPrincipals counts the config `principals:`, inert ones included;
	// any at all turns authentication on.
	DeclaredPrincipals() int
	// ShortAuthSecrets names each hand-set bearer secret under 32 characters
	// (config.Config.ShortAuthSecrets): names only, never a value.
	ShortAuthSecrets() []string
	// LoginPrincipals counts the declared principals that can log in (their
	// token_env set in this environment).
	LoginPrincipals() int
	// ConfigWarnings returns the non-fatal advisories config-load already
	// produces — an agent holding a tool whose capability gate is empty, a
	// principal whose token env is unset, a layered override.
	//
	// They existed and were logged ONCE at boot, where an operator debugging a
	// week later never sees them. doctor inspected no agents at all, so the most
	// common "why is my agent not doing that" went unmentioned by the command
	// people run precisely to be told what is wrong.
	ConfigWarnings() []string
	// ProxyThrottleWarning is the server's boot warning for a reverse proxy
	// that auth.trusted_proxies does not list, "" for none.
	ProxyThrottleWarning() string
	// AWSAuthProviders returns the declared providers that authenticate with
	// AWS credentials (an `auth:` block, RFC EM), by id.
	AWSAuthProviders() map[string]AWSAuthProvider
	// TokenHasher is the operator-token hasher the server would build from
	// this environment (explicit pepper, derived from the secret key, or none).
	TokenHasher() (auth.TokenHasher, error)
	// HostEngineCommands reports whether an agent's workspace commands can
	// run on this host as the loomcycle user (the local workspace worker's
	// host engine), which on EC2 can reach the instance metadata service.
	HostEngineCommands() bool
	// Embedder describes the memory embedder the server would build, or nil
	// when none is configured. An error is what would stop the server at boot.
	Embedder() (*DoctorEmbedder, error)
	// ProviderEndpoint is where a provider's calls go, "" when unknown.
	ProviderEndpoint(id string) string
	// PostQuantum is crypto.post_quantum, resolved (RFC JD).
	PostQuantum() string
	// StoredKeyTypes counts the store's crypto keys by type; nil when there is
	// no store yet.
	StoredKeyTypes(ctx context.Context) (map[string]int, error)
	// CodeAuthoring is who may author code (RFC JF) and the stored code no
	// operator is known to have written. The decision is known whenever its
	// Value is not empty, also beside an error.
	CodeAuthoring(ctx context.Context) (codeauthor.Decision, stored.Report, error)
	// EdgeGateProbes lists the endpoints the configured header and awsiam
	// sign-in gates reach at sign-in time (RFC FA P3).
	EdgeGateProbes() []DoctorEdgeProbe
	// Workspaces is the workspace block (RFC GW) as doctor reports it.
	Workspaces() DoctorWorkspaces
}

// DoctorWorkspaces is the workspace configuration doctor reports.
type DoctorWorkspaces struct {
	// Mode is workspace.mode, resolved: off, local, remote or local+remote.
	Mode string
	// LocalTenant and LocalRoot are the local worker's tenant ("" in open
	// mode) and directory, LocalTenantWhy why that tenant; empty unless the
	// mode starts it.
	LocalTenant, LocalTenantWhy, LocalRoot string
	// Endpoint is the worker endpoint's listen address when the mode
	// attaches workers of their own.
	Endpoint string
	// InertGrants are the agents whose workspace grant reaches nothing.
	InertGrants []string
	// PersonalWorkers is workspace.personal_workers (RFC GW P13).
	PersonalWorkers bool
	// LocalShared is workspace.local_shared, and SharedReason why more than
	// one principal can sign in as config shows it ("" for one).
	LocalShared  bool
	SharedReason string
}

// DoctorEmbedder is the configured memory embedder, as doctor reports it.
type DoctorEmbedder struct {
	Provider  string // the provider id the block resolved to
	Key       string // the embedder constructor (memory.embedder.api, or derived)
	Model     string
	Dimension int // 0 = learned on the first call (ollama)
	// AWS is the provider's AWS authentication when the embedder signs with
	// it (api: bedrock); nil otherwise.
	AWS *AWSAuthProvider
}

// AWSAuthProvider is one provider's AWS authentication, as doctor checks it.
type AWSAuthProvider struct {
	BaseURL string
	Auth    config.ProviderAuth
}

// awsIdentityForDoctor resolves a provider's AWS credentials and asks STS whom
// they belong to. A seam so tests need no AWS.
var awsIdentityForDoctor = func(ctx context.Context, p AWSAuthProvider) (account, arn, source string, err error) {
	ext := ""
	if p.Auth.ExternalIDEnv != "" {
		ext = os.Getenv(p.Auth.ExternalIDEnv)
	}
	a, err := awsauth.New(ctx, awsauth.Config{
		Mode: p.Auth.Type, Region: p.Auth.Region, Service: p.Auth.Service, BaseURL: p.BaseURL,
		Chain: awsauth.ChainOptions{RoleARN: p.Auth.RoleARN, ExternalID: ext, SessionName: p.Auth.SessionName},
	})
	if err != nil {
		return "", "", "", err
	}
	return a.CallerIdentity(ctx)
}

// awsListModelsForDoctor lists the models a provider's Bedrock host serves,
// through its AWS credentials. A seam so tests need no AWS.
var awsListModelsForDoctor = func(ctx context.Context, p AWSAuthProvider) ([]string, error) {
	ext := ""
	if p.Auth.ExternalIDEnv != "" {
		ext = os.Getenv(p.Auth.ExternalIDEnv)
	}
	a, err := awsauth.New(ctx, awsauth.Config{
		Mode: p.Auth.Type, Region: p.Auth.Region, Service: p.Auth.Service, BaseURL: p.BaseURL,
		Chain: awsauth.ChainOptions{RoleARN: p.Auth.RoleARN, ExternalID: ext, SessionName: p.Auth.SessionName},
	})
	if err != nil {
		return nil, err
	}
	return a.ListModels(ctx)
}

// checkEmbedder reports the memory embedder (RFC EV §5.5). A Bedrock one signs
// with its provider's AWS credentials, which checkAWSProviders reports, so
// here only the model is checked: listed in the region, or a warning (a wrong
// id, a model the region does not serve, or no access to it).
func checkEmbedder(r *doctorRun, cfg configForDoctor) {
	const label = "Embedder"
	e, err := cfg.Embedder()
	if err != nil {
		r.fail(label, err.Error()+" (the server exits at boot on this)")
		return
	}
	if e == nil {
		return
	}
	dim := fmt.Sprintf("%d dimensions", e.Dimension)
	if e.Dimension == 0 {
		dim = "dimension learned on the first call"
	}
	detail := fmt.Sprintf("%s via the %s embedder, model %s, %s", e.Provider, e.Key, e.Model, dim)
	if e.AWS == nil {
		r.pass(label, detail)
		return
	}
	detail += fmt.Sprintf("; signs with provider %s's AWS credentials (reported above)", e.Provider)
	ctx, cancel := timeoutContext(10 * time.Second)
	ids, err := awsListModelsForDoctor(ctx, *e.AWS)
	cancel()
	switch {
	case err != nil:
		r.warn(label, fmt.Sprintf("%s; could not list the models in %s to check the model: %v", detail, e.AWS.Auth.Region, err))
	case !slices.Contains(ids, e.Model):
		r.warn(label, fmt.Sprintf("%s; %s is not listed in %s: check the model id, the region, and that the account has access to it", detail, e.Model, e.AWS.Auth.Region))
	default:
		r.pass(label, fmt.Sprintf("%s; listed in %s", detail, e.AWS.Auth.Region))
	}
}

// checkAWSProviders reports, for each provider that authenticates with AWS
// credentials, whose credentials it would use (never the credentials), and
// warns when an agent could reach the instance metadata service through a
// workspace command run on this host.
func checkAWSProviders(r *doctorRun, cfg configForDoctor) {
	aws := cfg.AWSAuthProviders()
	ids := make([]string, 0, len(aws))
	for id := range aws {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		p := aws[id]
		label := fmt.Sprintf("Provider %s", id)
		ctx, cancel := timeoutContext(10 * time.Second)
		account, arn, source, err := awsIdentityForDoctor(ctx, p)
		cancel()
		if err != nil {
			r.warn(label, fmt.Sprintf("%s (%s): no usable AWS credentials: %v", p.Auth.Type, p.Auth.Region, err))
			continue
		}
		r.pass(label, fmt.Sprintf("%s (%s) as %s in account %s, from %s", p.Auth.Type, p.Auth.Region, arn, account, source))
	}
	if len(aws) > 0 && cfg.HostEngineCommands() {
		r.warn("AWS credentials and the host workspace engine",
			"workspace.mode starts the local workspace worker, whose host engine runs a workspace command on this host as the loomcycle user, and such a command can read the instance role's credentials from the metadata service on EC2. "+
				"Run workspaces on attached workers with the container engine, or set the IMDS hop limit to 1 when loomcycle runs in a container, and do not serve workspaces here where the role can reach sensitive data.")
	}
}

// providerListFromConfig collects every provider name referenced
// anywhere in the config — top-level priority, per-agent
// providers/pin, per-user-tier overlays. Sorted + de-duped for stable
// output. An operator running entirely off per-agent pins (empty
// top-level provider_priority) still gets per-provider key checks.
func providerListFromConfig(cfg configForDoctor) []string {
	seen := map[string]struct{}{}
	add := func(ps []string) {
		for _, p := range ps {
			if p != "" {
				seen[p] = struct{}{}
			}
		}
	}
	add(cfg.ProviderPriorityList())
	add(cfg.AgentProviderHints())
	add(cfg.UserTierProviderHints())
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// checkTokenPepper reports where the operator-token pepper comes from (RFC ES
// D2). Doctor does not open the database, so it cannot count the token rows
// still on an older hash; the server logs that at every boot.
func checkTokenPepper(r *doctorRun, cfg configForDoctor, authOn bool) {
	const label = "Token pepper"
	h, err := cfg.TokenHasher()
	if err != nil {
		r.fail(label, err.Error())
		return
	}
	switch h.Source() {
	case auth.PepperExplicit:
		r.warn(label, "LOOMCYCLE_OPERATOR_TOKEN_PEPPER is legacy and will be removed; set LOOMCYCLE_SECRET_KEY beside it, and its tokens move onto the derived pepper at their next login")
	case auth.PepperDerived:
		if h.HasLegacy() {
			r.warn(label, "derived from LOOMCYCLE_SECRET_KEY; LOOMCYCLE_OPERATOR_TOKEN_PEPPER is legacy, kept only so its tokens log in and move onto the derived pepper. Remove it once the server's boot log reports no row left under it")
			return
		}
		r.pass(label, "derived from LOOMCYCLE_SECRET_KEY; tokens minted before it log in only once reviewed and rewrapped with `loomcycle tokens rewrap`")
	default:
		if authOn {
			r.warn(label, "none — anyone who can write the database can mint a working token; set LOOMCYCLE_SECRET_KEY (a pepper is derived from it) or LOOMCYCLE_OPERATOR_TOKEN_PEPPER")
		} else {
			r.pass(label, "none (no auth configured)")
		}
	}
}

// checkSecretFileModes WARNs when the SQLite data directory or the auth.env
// beside the config is open to the group or other users (E-6). It never
// changes a mode: the directory may be a shared volume.
func checkSecretFileModes(r *doctorRun, cfg configForDoctor, stack ConfigStack) {
	if b := cfg.StorageBackend(); b == "" || b == "sqlite" {
		dir := cfg.StorageDataDir()
		if dir == "" {
			dir = "./data"
		}
		if perm, open, err := OpenToOthers(dir); err == nil && open {
			r.warn("Data directory permissions", fmt.Sprintf(
				"%s is mode %04o: other local users can read the store (transcripts, token hashes). chmod 700 it unless another service must share it", dir, perm))
		}
	}
	if len(stack.Files) > 0 {
		authEnv := filepath.Join(filepath.Dir(stack.Files[len(stack.Files)-1]), authEnvFileName)
		if perm, open, err := OpenToOthers(authEnv); err == nil && open {
			r.warn("auth.env permissions", fmt.Sprintf(
				"%s is mode %04o and holds a bearer token: chmod 600 it", authEnv, perm))
		}
	}
}

// checkStorageBackend reports whether the configured backend is
// reachable enough for doctor's purpose:
//
//   - sqlite: data dir creatable + a probe file writable
//   - postgres: DSN non-empty (full Open() is too heavy for a v1
//     diagnostic; v0.11.2 can grow a real connectivity check)
func checkStorageBackend(cfg configForDoctor) (detail string, ok bool) {
	backend := cfg.StorageBackend()
	if backend == "" {
		backend = "sqlite"
	}
	switch backend {
	case "sqlite":
		dir := cfg.StorageDataDir()
		if dir == "" {
			dir = "./data"
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Sprintf("sqlite data dir %s not creatable: %v", dir, err), false
		}
		probe := filepath.Join(dir, ".loomcycle-doctor-probe")
		if err := os.WriteFile(probe, []byte("probe"), 0o600); err != nil {
			return fmt.Sprintf("sqlite data dir %s not writable: %v", dir, err), false
		}
		_ = os.Remove(probe)
		return fmt.Sprintf("sqlite at %s (writable)", dir), true
	case "postgres":
		dsn := cfg.StoragePgDSN()
		if dsn == "" {
			return "postgres backend selected but DSN empty (set storage.pg_dsn or LOOMCYCLE_PG_DSN)", false
		}
		return fmt.Sprintf("postgres at %s (DSN set; connectivity check deferred to v0.11.2)", maskDSN(dsn)), true
	}
	return fmt.Sprintf("unknown backend %q", backend), false
}

func configListenAddr(cfg configForDoctor) string {
	if v := cfg.ListenAddrValue(); v != "" {
		return v
	}
	return "127.0.0.1:8787"
}

// checkPortBindable tries to listen on the address briefly. The bound
// listener is closed immediately — we just want to know whether the
// port is available right now. A FAIL here usually means another
// loomcycle is already running or another process owns the port.
func checkPortBindable(addr string) error {
	d := &net.ListenConfig{}
	// 1s deadline keeps doctor fast even when the address is bad.
	// SO_REUSEADDR semantics differ per OS — a clean Close immediately
	// after binding is the portable way to check "could I have bound
	// here?" without racing the actual server.
	ctx, cancel := timeoutContext(1 * time.Second)
	defer cancel()
	l, err := d.Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return l.Close()
}

// isAddrInUse reports whether a bind error is EADDRINUSE — i.e. the
// address is already taken (very likely by a runtime that already owns
// this state), as opposed to a permission or bad-address error.
func isAddrInUse(err error) bool { return errors.Is(err, syscall.EADDRINUSE) }
