package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// FontDefStore persists the FontDef substrate (RFC HM Amendment 5 §A5.1): a
// tenant's own WOFF2 font families, versioned per (tenant, name) with an
// active pointer per (tenant, name), as DesignSystemDef.
//
// A version's definition names its faces by SHA-256; the face files live in
// their own table keyed by (tenant, sha256), so the bytes never travel in a
// definition's JSON and one file serves every version that names it. Every
// read takes the tenant and matches it in the query: no path returns, lists or
// answers for another tenant's row or file, by def_id or by hash.
type FontDefStore interface {
	// FontDefCreate appends row as the next version of (row.TenantID,
	// row.Name) in one transaction with files, the face files the row's
	// definition names that the call uploads. A file the tenant already holds
	// is not stored twice. refs are the faces the definition names; each must
	// be one of files or a file the tenant already holds, else *ErrNotFound
	// (Kind "font_file"). After the write the tenant's stored font bytes must
	// be at most maxTenantBytes, else *ErrFontQuota and nothing is written.
	// Two creates of one tenant are serialised on the quota, so they cannot
	// both pass it.
	FontDefCreate(ctx context.Context, row FontDefRow, refs []string, files []FontFile, maxTenantBytes int64) (FontDefRow, error)
	// FontDefGet returns the version defID of tenantID; *ErrNotFound when it
	// is missing or another tenant's.
	FontDefGet(ctx context.Context, tenantID, defID string) (FontDefRow, error)
	// FontDefListByName returns tenantID's versions of name, newest first.
	FontDefListByName(ctx context.Context, tenantID, name string) ([]FontDefRow, error)
	// FontDefListNames summarises tenantID's names, by name.
	FontDefListNames(ctx context.Context, tenantID string) ([]FontDefNameSummary, error)
	// FontDefSetActive points (tenantID, name) at defID; it refuses a defID
	// that is not a live version of that tenant and name.
	FontDefSetActive(ctx context.Context, tenantID, name, defID, promotedBy string) error
	// FontDefGetActive is the version (tenantID, name) points at;
	// *ErrNotFound when there is no pointer.
	FontDefGetActive(ctx context.Context, tenantID, name string) (FontDefRow, error)
	// FontDefSetRetired sets defID's retired flag; retiring the active
	// version clears its pointer in the same transaction. Files stay: a
	// surface that pinned the font keeps drawing it.
	FontDefSetRetired(ctx context.Context, tenantID, defID string, retired bool) error
	// FontFileGet is tenantID's face file sha256, bytes included;
	// *ErrNotFound when it is missing or another tenant's.
	FontFileGet(ctx context.Context, tenantID, sha256 string) (FontFile, error)
	// FontFileUsage is the bytes of font files tenantID stores.
	FontFileUsage(ctx context.Context, tenantID string) (int64, error)
}

// FontDefRow is one version of a tenant font family. Definition is the
// family as the FontDef tool canonicalised it ({family, license, faces:
// [{weight, style, unicode_range?, sha256, size}]}); the store reads only the
// face hashes it is handed. ContentSHA256 is over the name and that body,
// which names each face by hash, so it covers the bytes too.
type FontDefRow struct {
	DefID         string          `json:"def_id"`
	TenantID      string          `json:"tenant_id,omitempty"`
	Name          string          `json:"name"`
	Version       int             `json:"version"`
	ParentDefID   string          `json:"parent_def_id,omitempty"`
	Definition    json.RawMessage `json:"definition"`
	Description   string          `json:"description,omitempty"`
	ContentSHA256 string          `json:"content_sha256"`
	CreatedAt     time.Time       `json:"created_at"`
	// CreatedBy is the subject of the tenant operator who wrote the version.
	CreatedBy string `json:"created_by,omitempty"`
	Retired   bool   `json:"retired"`
}

// FontDefNameSummary is one font name of a tenant.
type FontDefNameSummary struct {
	Name             string    `json:"name"`
	VersionCount     int       `json:"version_count"`
	LiveVersionCount int       `json:"live_version_count"`
	LatestVersion    int       `json:"latest_version"`
	ActiveDefID      string    `json:"active_def_id,omitempty"`
	ActiveVersion    int       `json:"active_version,omitempty"`
	LastUpdated      time.Time `json:"last_updated"`
}

// FontFile is one stored face file of a tenant, named by its SHA-256 (lower
// hex) and checked as WOFF2 before it is stored.
type FontFile struct {
	TenantID  string    `json:"tenant_id,omitempty"`
	SHA256    string    `json:"sha256"`
	Size      int64     `json:"size"`
	Data      []byte    `json:"-"`
	CreatedAt time.Time `json:"created_at"`
}

// ErrFontQuota refuses a FontDef write that would take a tenant's stored
// font files over its bound.
type ErrFontQuota struct {
	Used, Adding, Limit int64
}

func (e *ErrFontQuota) Error() string {
	return fmt.Sprintf("font files over the tenant's bound: %d bytes stored, %d new, at most %d", e.Used, e.Adding, e.Limit)
}
