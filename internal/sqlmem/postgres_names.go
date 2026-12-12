package sqlmem

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// Scope schema and role names (RFC HY).
//
// A scope's agent plane is schema sqlmem_s_<h> reached through role
// sqlmem_r_<h>; its doc plane (scopePlane) is sqlmem_d_<h> through
// sqlmem_dr_<h>, the same <h>, so either pair is derivable from the other.
//
// Version 1 (legacy) hashes the scope key alone. Postgres roles are
// cluster-wide, so two deployments on one cluster derived the same role for
// the same scope. Version 2 also hashes the installation id (a random value
// kept in sqlmem_meta.installation, one per SQL Memory database) and carries a
// versioned prefix (sqlmem_s2_ ...), so every name says which derivation made
// it. A database uses one version at a time (names_version); the
// `loomcycle sqlmem migrate-names` command moves it between them with every
// server stopped.

// pgIdentRe is the shape EVERY interpolated identifier must match before it is
// placed into DDL (pgNamer produces exactly this). Hex-only names are
// injection-proof by construction; the assertion + q() quoting are belt-and-
// braces.
var pgIdentRe = regexp.MustCompile(`^sqlmem_(?:s|r|d|dr)2?_[0-9a-f]{32}$`)

// pgSchemaNameRe finds an agent- or doc-plane schema name of either version
// inside a statement (restore rewrites them; pgRewriteSchemaNames).
var pgSchemaNameRe = regexp.MustCompile(`\bsqlmem_(?:s|d)2?_[0-9a-f]{32}\b`)

// pgPrefixes are one version's four name prefixes.
type pgPrefixes struct {
	agentSchema, agentRole, docSchema, docRole string
}

var (
	pgPrefixesV1 = pgPrefixes{"sqlmem_s_", "sqlmem_r_", "sqlmem_d_", "sqlmem_dr_"}
	pgPrefixesV2 = pgPrefixes{"sqlmem_s2_", "sqlmem_r2_", "sqlmem_d2_", "sqlmem_dr2_"}
)

// pgPrefixesFor returns the prefixes of a names version (1 or 2).
func pgPrefixesFor(version int) pgPrefixes {
	if version == 2 {
		return pgPrefixesV2
	}
	return pgPrefixesV1
}

// pgNamer derives scope names for one installation and names version.
type pgNamer struct {
	installation string // the installation id (used by version 2 only)
	version      int    // 1 (legacy) or 2
}

func (n pgNamer) prefixes() pgPrefixes { return pgPrefixesFor(n.version) }

// names derives the (schema, role) pair for a ScopeKey by hashing a canonical
// key string. Durable scopes hash (tenant, scope, scope_id) — matching the
// sqlite tier's tenant-keyed durable files; the ephemeral run scope hashes
// (run, run_id) WITHOUT tenant (run ids are globally unique). Version 2
// prepends the installation id. The 128-bit hash makes collisions negligible
// and the names fit Postgres's 63-char identifier limit. Components cannot
// contain the 0x1f separator (ScopeKey.validate), so the join is unambiguous.
func (n pgNamer) names(key ScopeKey) (schema, role string, err error) {
	var canon string
	if key.Scope == runScope {
		if strings.TrimSpace(key.ScopeID) == "" {
			return "", "", fmt.Errorf("sqlmem: empty run id")
		}
		canon = "run\x1f" + key.ScopeID
	} else {
		if key.Tenant == "" || key.Scope == "" || key.ScopeID == "" {
			return "", "", fmt.Errorf("sqlmem: empty scope key component")
		}
		// Enforced, not assumed. A component carrying the separator makes this join
		// ambiguous, so distinct scopes would derive the same schema and the same
		// LOGIN role — see ScopeKey.validate for why the comment alone was not enough.
		if err := key.validate(); err != nil {
			return "", "", err
		}
		canon = key.Tenant + "\x1f" + key.Scope + "\x1f" + key.ScopeID
	}
	switch n.version {
	case 1:
	case 2:
		if !pgInstallationRe.MatchString(n.installation) {
			return "", "", fmt.Errorf("sqlmem: no valid installation id for version 2 names")
		}
		canon = "v2\x1f" + n.installation + "\x1f" + canon
	default:
		return "", "", fmt.Errorf("sqlmem: unknown names version %d", n.version)
	}
	sum := sha256.Sum256([]byte(canon))
	h := hex.EncodeToString(sum[:16]) // 32 hex chars = 128 bits
	p := n.prefixes()
	schema, role = p.agentSchema+h, p.agentRole+h
	if key.isDoc() {
		schema, role = p.docSchema+h, p.docRole+h
	}
	if !pgIdentRe.MatchString(schema) || !pgIdentRe.MatchString(role) {
		return "", "", fmt.Errorf("sqlmem: derived identifier failed validation")
	}
	return schema, role, nil
}

// pgInstallationRe is an installation id: 128 random bits in hex.
var pgInstallationRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// pgNamesVersion reports which version a schema or role name was derived by
// (0 for a name that is neither).
func pgNamesVersion(name string) int {
	if !pgIdentRe.MatchString(name) {
		return 0
	}
	for _, p := range []string{pgPrefixesV2.agentSchema, pgPrefixesV2.agentRole, pgPrefixesV2.docSchema, pgPrefixesV2.docRole} {
		if strings.HasPrefix(name, p) {
			return 2
		}
	}
	return 1
}

// pgDocPair derives the doc plane's (schema, role) from an agent-plane schema
// name of either version, as the GC sweepers and the drop path hold only that.
func pgDocPair(agentSchema string) (schema, role string, ok bool) {
	p := pgPrefixesFor(pgNamesVersion(agentSchema))
	h, found := strings.CutPrefix(agentSchema, p.agentSchema)
	if !found {
		return "", "", false
	}
	schema, role = p.docSchema+h, p.docRole+h
	if !pgIdentRe.MatchString(schema) || !pgIdentRe.MatchString(role) {
		return "", "", false
	}
	return schema, role, true
}

// pgAgentRole derives the agent plane's role from its schema name, of either
// version.
func pgAgentRole(agentSchema string) (role string, ok bool) {
	p := pgPrefixesFor(pgNamesVersion(agentSchema))
	h, found := strings.CutPrefix(agentSchema, p.agentSchema)
	if !found {
		return "", false
	}
	role = p.agentRole + h
	return role, pgIdentRe.MatchString(role)
}

// pgRewriteSchemaNames replaces every SQL Memory schema name (agent or doc
// plane, either version) in stmts with target. A dump's statements name the
// schema they were exported from, which is another installation's, or this
// one's under the other names version; restore runs them against target. The
// names are 128-bit hex hashes behind a fixed prefix, so nothing else in a
// statement matches.
func pgRewriteSchemaNames(stmts []string, target string) []string {
	out := make([]string, len(stmts))
	for i, s := range stmts {
		out[i] = pgSchemaNameRe.ReplaceAllLiteralString(s, target)
	}
	return out
}
