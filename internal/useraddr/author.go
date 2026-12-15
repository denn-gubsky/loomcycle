package useraddr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Policy is the part of git.author that decides how a person is named: the
// fallback domain, whether the tenant enters the fallback address (RFC IF),
// the label the shared tenant "" gets there, and the gates whose verified
// address is trusted (nil: every gate).
type Policy struct {
	Domain          string
	TenantInAddress bool
	// SharedTenantLabel labels the tenant "" in the fallback address (RFC IF
	// Q3): git.author.deployment_label, else the stored deployment id's
	// DeploymentIDLabel. Every runtime path sets it from the label resolved
	// at boot (boot stops when the store cannot give one). Left "", the
	// shared tenant's address carries no tenant label:
	// <local>@users.<domain>.
	SharedTenantLabel string
	EmailGates        []string
}

// The Author sources.
const (
	SourceVerified = "verified"
	SourceFallback = "fallback"
)

// Author is who a commit made for a person names as its author, and where
// its address came from. It is what every such commit shows, so not secret.
type Author struct {
	Name   string `json:"name"`
	Email  string `json:"email"`
	Source string `json:"source"`
}

// Directory is what an author is read from: the user row (its display name)
// and the user's sign-in identities (their addresses). The store implements
// it.
type Directory interface {
	UserGet(ctx context.Context, tenantID, subject string) (store.UserRow, error)
	UserIdentityListSubject(ctx context.Context, tenantID, subject string) ([]store.UserIdentityRow, error)
}

// Author is the name and address the person (tenant, subject) is named by.
// The name is the user row's display name, else the subject. The address is
// the verified one Verified picks among p.EmailGates, else p.Fallback. A
// store fault is logged and falls back: the fallback names the person
// without an address nobody verified, so a directory read never decides
// more than which honest name is used. dir may be nil (fallbacks only).
func (p Policy) Author(ctx context.Context, dir Directory, tenant, subject string) Author {
	a := Author{Name: HeaderSafe(subject), Email: p.Fallback(tenant, subject), Source: SourceFallback}
	if a.Name == "" {
		a.Name = legacyLocal(subject)
	}
	if dir == nil {
		return a
	}
	row, err := dir.UserGet(ctx, tenant, subject)
	var nf *store.ErrNotFound
	switch {
	case err == nil:
		if n := HeaderSafe(row.DisplayName); n != "" {
			a.Name = n
		}
	case !errors.As(err, &nf):
		slog.WarnContext(ctx, "useraddr: reading the author's user row failed", "tenant", tenant, "subject", subject, "err", err)
	}
	ids, err := dir.UserIdentityListSubject(ctx, tenant, subject)
	if err != nil {
		slog.WarnContext(ctx, "useraddr: reading the author's sign-in identities failed", "tenant", tenant, "subject", subject, "err", err)
		return a
	}
	if addr, ok := Verified(ids, p.EmailGates); ok {
		a.Email, a.Source = addr, SourceVerified
	}
	return a
}

// Fallback is the address a person with no verified address is named by.
// With TenantInAddress off it is today's <local>@users.<domain>, the subject
// mapped by SafeLocal. With it on (RFC IF) it is
// <Local(subject)>@<TenantLabel(tenant)>.users.<domain>, unique per (tenant,
// subject). The shared tenant "" has no id to read a label from, and its
// hash would be the same on every deployment, so it gets
// p.SharedTenantLabel: <local>@<deployment-label>.users.<domain>, unique per
// deployment (RFC IF Q3a).
func (p Policy) Fallback(tenant, subject string) string {
	if !p.TenantInAddress {
		return legacyLocal(subject) + "@users." + p.Domain
	}
	label := TenantLabel(tenant)
	if tenant == "" {
		label = p.SharedTenantLabel
	}
	if label == "" {
		return Local(subject) + "@users." + p.Domain
	}
	return Local(subject) + "@" + label + ".users." + p.Domain
}

// The DNS label and address local-part length limits.
const (
	maxLabel = 63
	maxLocal = 64
)

// TenantLabel is tenant as a DNS label: lower-cased, '_' turned into '-',
// leading and trailing '-' trimmed. When that changed anything, left nothing
// or does not fit 63, '-' and the first 8 hex digits of SHA-256 of the
// tenant id are appended, the part before cut to fit, so two tenant ids
// never share a label (but for a 32-bit hash collision). For "" that is the
// hash alone, the same on every deployment, which is why Fallback labels
// the shared tenant by Policy.SharedTenantLabel instead.
func TenantLabel(tenant string) string {
	l := strings.Trim(strings.ReplaceAll(strings.ToLower(tenant), "_", "-"), "-")
	if l == tenant && l != "" && len(l) <= maxLabel {
		return l
	}
	return withHash(l, tenant, maxLabel)
}

// Local is subject as an address's local part under RFC IF: lower-cased and
// mapped as SafeLocal maps it. When that changed anything, left nothing or
// does not fit 64, '-' and the first 8 hex digits of SHA-256 of the subject
// are appended, the part before cut to fit, so "Anna", "anna b" and
// "anna-b" are three addresses. A subject already lower-case and safe keeps
// its exact local part.
func Local(subject string) string {
	l := SafeLocal(strings.ToLower(subject))
	if l == subject && l != "" && len(l) <= maxLocal {
		return l
	}
	return withHash(l, subject, maxLocal)
}

// withHash is prefix + "-" + 8 hex of SHA-256(of), prefix cut so the whole
// fits max. A '-' left at the cut is trimmed, so the label never holds
// "--" before the hash; an empty prefix gives the hash alone.
func withHash(prefix, of string, max int) string {
	sum := sha256.Sum256([]byte(of))
	h := hex.EncodeToString(sum[:4])
	if n := max - len(h) - 1; len(prefix) > n {
		prefix = prefix[:n]
	}
	prefix = strings.TrimRight(prefix, "-")
	if prefix == "" {
		return h
	}
	return prefix + "-" + h
}

// SafeLocal is s with every character outside [A-Za-z0-9._-] turned into
// '-' (one per character, so the result is ASCII and as long in bytes as s
// is in characters). "" stays "".
func SafeLocal(s string) string {
	b := make([]byte, 0, len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b = append(b, byte(r))
		default:
			b = append(b, '-')
		}
	}
	return string(b)
}

// legacyLocal is the local part before RFC IF: SafeLocal, "agent" for "".
func legacyLocal(s string) string {
	if l := SafeLocal(s); l != "" {
		return l
	}
	return "agent"
}

// HeaderSafe is s with the characters a commit header cannot carry (<, >,
// line breaks, NUL) dropped and its spaces trimmed.
func HeaderSafe(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		switch r {
		case '<', '>', '\n', '\r', 0:
			return -1
		}
		return r
	}, s))
}
