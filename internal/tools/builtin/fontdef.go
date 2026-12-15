package builtin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// FontDef keeps a tenant's own WOFF2 font families (RFC HM Amendment 5 §A5.1,
// P4): a family name, a license, and up to eight faces, versioned like a
// design system with the ops create, fork, get, list, retire and promote, plus
// face, which returns one stored face file.
//
// Written by people only (D25): a font is a parser input the core takes only
// from a tenant operator. Like EgressRouteDef it is NOT an in-run tool: it is
// not in the boot catalog, so no agent's tools can name it, it refuses any
// call made with a run on ctx, and it refuses a principal without
// substrate:tenant, so a surface that forgot its gate cannot hand it to a
// member. The operator surfaces (HTTP, gRPC, MCP, the Web UI) reach it
// through the connector.
//
// The tenant is tools.RunIdentity(ctx).TenantID, which the operator surfaces
// set from the authoritative principal, never from the input. A face file is
// stored once per tenant by its SHA-256 and a definition names it by that
// hash, so the bytes never travel in a definition's JSON and its
// content_sha256 covers them. No op reads another tenant's version or file:
// both read as not found, so a hash is no oracle across tenants.
type FontDef struct {
	Store store.FontDefStore
}

// FontDefToolName is the handler's name on the operator surfaces.
const FontDefToolName = "FontDef"

const fontDefDescription = `Store your tenant's own fonts: a WOFF2 family a design names for a font role beside the bundled families. ` +
	`A font is a name, a family display name, a license (required, e.g. OFL-1.1), and 1 to 8 faces, each a weight (100-900), a style (normal or italic), an optional CSS unicode_range, and the WOFF2 file as standard base64 (data) or, to reuse a face your tenant already stored, its sha256. ` +
	`Only WOFF2, at most 1 MiB a face and 32 MiB of font files a tenant; the core checks each file's WOFF2 header and table directory and never runs it. ` +
	`Versioned like a design system: create (promoted by default), fork (a new version, not promoted by default; faces default to the parent's), get, list, retire, promote; face returns one stored face file. ` +
	`A name is lower-case letters, digits and -, at most 40, and never a bundled font role's or family's. ` +
	`Fonts are written by the tenant's operators: no agent can call this. ` +
	`Do NOT use it to change a surface's look or type scale: that is DesignSystemDef or a surface's design overrides.`

const fontDefInputSchema = `{
  "type": "object",
  "properties": {
    "op":            {"type": "string", "enum": ["create","fork","get","list","retire","promote","face"], "description": "Operation to perform."},
    "name":          {"type": "string", "description": "The font's name (create, fork; list for one name's versions; get for the active version): lower-case letters, digits and -, 1 to 40, never a bundled font role's or family's."},
    "def_id":        {"type": "string", "description": "A version (get, retire, promote)."},
    "parent_def_id": {"type": "string", "description": "fork: the version to fork (default: the name's active version)."},
    "family":        {"type": "string", "description": "create (required), fork (default the parent's): the family's display name, letters, digits, spaces, - _ and ., at most 64 bytes."},
    "license":       {"type": "string", "description": "create (required), fork (default the parent's): the font's license as one short line, e.g. OFL-1.1 or \"proprietary: licensed to <org>\". Recorded, not judged."},
    "faces":         {"type": "array", "maxItems": 8, "description": "create (required), fork (default the parent's): 1 to 8 faces. Each takes data (a new file) or sha256 (a file your tenant already stored), never both.",
      "items": {"type": "object", "properties": {
        "weight":        {"type": "integer", "minimum": 100, "maximum": 900},
        "style":         {"type": "string", "enum": ["normal","italic"]},
        "unicode_range": {"type": "string", "description": "A CSS unicode-range, e.g. U+0000-00FF, U+0131."},
        "data":          {"type": "string", "description": "The WOFF2 file as standard base64, at most 1 MiB decoded."},
        "sha256":        {"type": "string", "description": "A face file your tenant already stored, by its SHA-256 (lower-case hex)."}
      }, "required": ["weight","style"]}},
    "description":   {"type": "string", "description": "create, fork: why this version."},
    "promote":       {"type": "boolean", "description": "create defaults true, fork defaults false."},
    "retired":       {"type": "boolean", "description": "retire: true to retire, false to un-retire."},
    "sha256":        {"type": "string", "description": "face: the face file to return."}
  },
  "required": ["op"]
}`

type fontFaceInput struct {
	Weight       int    `json:"weight"`
	Style        string `json:"style"`
	UnicodeRange string `json:"unicode_range,omitempty"`
	Data         string `json:"data,omitempty"`
	SHA256       string `json:"sha256,omitempty"`
}

type fontDefInput struct {
	Op          string          `json:"op"`
	Name        string          `json:"name,omitempty"`
	DefID       string          `json:"def_id,omitempty"`
	ParentDefID string          `json:"parent_def_id,omitempty"`
	Family      string          `json:"family,omitempty"`
	License     string          `json:"license,omitempty"`
	Faces       []fontFaceInput `json:"faces,omitempty"`
	Description string          `json:"description,omitempty"`
	Promote     *bool           `json:"promote,omitempty"`
	Retired     *bool           `json:"retired,omitempty"`
	SHA256      string          `json:"sha256,omitempty"`
}

// fontDefBody is a version's stored definition: what the core checked, with
// each face named by its file's hash.
type fontDefBody struct {
	Family  string       `json:"family"`
	License string       `json:"license"`
	Faces   []fontFaceID `json:"faces"`
}

type fontFaceID struct {
	Weight       int    `json:"weight"`
	Style        string `json:"style"`
	UnicodeRange string `json:"unicode_range,omitempty"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
}

var fontSHA256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (f *FontDef) Name() string        { return FontDefToolName }
func (f *FontDef) Description() string { return fontDefDescription }
func (f *FontDef) InputSchema() json.RawMessage {
	return json.RawMessage(fontDefInputSchema)
}

// Execute implements tools.Tool.
func (f *FontDef) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	if f.Store == nil {
		return errResult("FontDef: not configured (no Store backend)"), nil
	}
	if tools.RunID(ctx) != "" {
		return errResult("FontDef is not available inside a run; fonts are uploaded by a tenant operator through the operator surfaces"), nil
	}
	// The surfaces gate at substrate:tenant; checked here too, so a surface
	// that forgot its gate cannot let a member upload a parser input. No
	// principal is the open-mode operator.
	if p, ok := auth.PrincipalFromContext(ctx); ok && !auth.HasScope(p.Scopes, auth.ScopeTenant) {
		return errResult("FontDef needs " + auth.ScopeTenant + ": fonts are uploaded by the tenant's operators"), nil
	}
	var in fontDefInput
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return errResult(fmt.Sprintf("invalid input JSON: %s", err)), nil
	}
	tenant := tools.RunIdentity(ctx).TenantID
	aclOp := in.Op
	if aclOp == "face" {
		aclOp = "get" // reading a face is reading the font
	}
	if res, refused := tools.AuthorizeDefOp(ctx, "font", aclOp, defOpNames(ctx, in.Name, func(ctx context.Context, id string) (string, string, error) {
		row, err := f.Store.FontDefGet(ctx, tenant, id)
		return row.Name, row.TenantID, err
	}, in.DefID, in.ParentDefID)...); refused {
		return res, nil
	}
	switch in.Op {
	case "create":
		return f.execCreate(ctx, tenant, in), nil
	case "fork":
		return f.execFork(ctx, tenant, in), nil
	case "get":
		return f.execGet(ctx, tenant, in), nil
	case "list":
		return f.execList(ctx, tenant, in), nil
	case "retire":
		return f.execRetire(ctx, tenant, in), nil
	case "promote":
		return f.execPromote(ctx, tenant, in), nil
	case "face":
		return f.execFace(ctx, tenant, in), nil
	case "":
		return errResult("missing required field: op"), nil
	}
	return errResult(fmt.Sprintf("unknown op %q (must be one of: create, fork, get, list, retire, promote, face)", in.Op)), nil
}

// fontRequest is a checked write: the version to store, the faces it names
// and the files it uploads.
type fontRequest struct {
	row   store.FontDefRow
	refs  []string
	files []store.FontFile
}

// checkFaces checks each face's descriptors and file, decoding and checking
// uploads as WOFF2 and resolving each sha256 within the tenant. It returns the
// faces sorted (weight, style, unicode_range) so a family hashes the same in
// any order, the hashes named, and the files to store.
func (f *FontDef) checkFaces(ctx context.Context, op, tenant string, faces []fontFaceInput) ([]fontFaceID, []string, []store.FontFile, error) {
	if len(faces) == 0 || len(faces) > fluid.MaxFontFaces {
		return nil, nil, nil, fmt.Errorf("%s: faces: 1 to %d", op, fluid.MaxFontFaces)
	}
	var (
		ids   []fontFaceID
		refs  []string
		files []store.FontFile
	)
	seen := map[string]bool{}
	for i, fc := range faces {
		if err := fluid.CheckFontFace(fc.Weight, fc.Style, fc.UnicodeRange); err != nil {
			return nil, nil, nil, fmt.Errorf("%s: face %d: %s", op, i+1, trimInvalid(err))
		}
		id := fontFaceID{Weight: fc.Weight, Style: fc.Style, UnicodeRange: strings.TrimSpace(fc.UnicodeRange)}
		switch {
		case fc.Data != "" && fc.SHA256 != "":
			return nil, nil, nil, fmt.Errorf("%s: face %d: data or sha256, not both", op, i+1)
		case fc.Data != "":
			if len(fc.Data) > base64.StdEncoding.EncodedLen(fluid.MaxFontFaceBytes) {
				return nil, nil, nil, fmt.Errorf("%s: face %d: the file is over %d bytes", op, i+1, fluid.MaxFontFaceBytes)
			}
			data, err := base64.StdEncoding.DecodeString(fc.Data)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("%s: face %d: data is not standard base64", op, i+1)
			}
			if err := fluid.CheckWOFF2(data); err != nil {
				return nil, nil, nil, fmt.Errorf("%s: face %d: %s", op, i+1, trimInvalid(err))
			}
			sum := sha256.Sum256(data)
			id.SHA256, id.Size = hex.EncodeToString(sum[:]), int64(len(data))
			files = append(files, store.FontFile{SHA256: id.SHA256, Size: id.Size, Data: data})
		case fc.SHA256 != "":
			if !fontSHA256Pattern.MatchString(fc.SHA256) {
				return nil, nil, nil, fmt.Errorf("%s: face %d: sha256 is 64 lower-case hex digits", op, i+1)
			}
			file, err := f.Store.FontFileGet(ctx, tenant, fc.SHA256)
			if err != nil {
				var nf *store.ErrNotFound
				if errors.As(err, &nf) {
					return nil, nil, nil, fmt.Errorf("%s: face %d: sha256 %q not found", op, i+1, fc.SHA256)
				}
				return nil, nil, nil, fmt.Errorf("%s: face %d: %v", op, i+1, err)
			}
			id.SHA256, id.Size = fc.SHA256, file.Size
		default:
			return nil, nil, nil, fmt.Errorf("%s: face %d: data (a WOFF2 file as base64) or sha256 is required", op, i+1)
		}
		key := fmt.Sprintf("%d/%s/%s", id.Weight, id.Style, id.UnicodeRange)
		if seen[key] {
			return nil, nil, nil, fmt.Errorf("%s: face %d: weight %d, style %s and unicode_range %q are named twice", op, i+1, id.Weight, id.Style, id.UnicodeRange)
		}
		seen[key] = true
		ids = append(ids, id)
		refs = append(refs, id.SHA256)
	}
	sort.Slice(ids, func(a, b int) bool {
		x, y := ids[a], ids[b]
		if x.Weight != y.Weight {
			return x.Weight < y.Weight
		}
		if x.Style != y.Style {
			return x.Style < y.Style
		}
		return x.UnicodeRange < y.UnicodeRange
	})
	return ids, refs, files, nil
}

func trimInvalid(err error) string {
	return strings.TrimPrefix(err.Error(), fluid.ErrInvalid.Error()+": ")
}

func (f *FontDef) newRequest(ctx context.Context, op, tenant, name, parent, family, license, description string, faces []fontFaceInput) (fontRequest, error) {
	if len(description) > DesignSystemDefMaxDescriptionBytes {
		return fontRequest{}, fmt.Errorf("%s: description (%d bytes) exceeds %d bytes", op, len(description), DesignSystemDefMaxDescriptionBytes)
	}
	if err := fluid.CheckFontFamily(family); err != nil {
		return fontRequest{}, fmt.Errorf("%s: %s", op, trimInvalid(err))
	}
	if err := fluid.CheckFontLicense(license); err != nil {
		return fontRequest{}, fmt.Errorf("%s: %s", op, trimInvalid(err))
	}
	ids, refs, files, err := f.checkFaces(ctx, op, tenant, faces)
	if err != nil {
		return fontRequest{}, err
	}
	body, err := json.Marshal(fontDefBody{Family: family, License: license, Faces: ids})
	if err != nil {
		return fontRequest{}, fmt.Errorf("%s: %v", op, err)
	}
	var subject string
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		subject = p.Subject
	}
	return fontRequest{
		row: store.FontDefRow{
			DefID:         mintFontDefID(),
			TenantID:      tenant,
			Name:          name,
			ParentDefID:   parent,
			Definition:    body,
			Description:   description,
			ContentSHA256: signDesignSystemDef(name, body),
			CreatedBy:     subject,
		},
		refs:  refs,
		files: files,
	}, nil
}

// save writes the request and, when promote, makes it active.
func (f *FontDef) save(ctx context.Context, op, tenant string, req fontRequest, promote bool) tools.Result {
	created, err := f.Store.FontDefCreate(ctx, req.row, req.refs, req.files, fluid.MaxTenantFontBytes)
	if err != nil {
		var (
			quota *store.ErrFontQuota
			nf    *store.ErrNotFound
		)
		switch {
		case errors.As(err, &quota):
			return errResult(fmt.Sprintf("%s: font_quota: %s", op, quota.Error()))
		case errors.As(err, &nf):
			return errResult(fmt.Sprintf("%s: sha256 %q not found", op, nf.ID))
		}
		return errResult(fmt.Sprintf("%s: %s", op, err))
	}
	if promote {
		if err := f.Store.FontDefSetActive(ctx, tenant, created.Name, created.DefID, req.row.CreatedBy); err != nil {
			return errResult(fmt.Sprintf("%s: promote: %s", op, err))
		}
	}
	out := fontDefRowMap(created)
	out["promoted"] = promote
	return okJSONResult(out)
}

func validFontName(op, name string) *tools.Result {
	if name == "" {
		r := errResult(op + ": missing required field: name")
		return &r
	}
	if err := fluid.ValidateFontDefName(name); err != nil {
		r := errResult(op + ": " + trimInvalid(err))
		return &r
	}
	return nil
}

func (f *FontDef) execCreate(ctx context.Context, tenant string, in fontDefInput) tools.Result {
	if r := validFontName("create", in.Name); r != nil {
		return *r
	}
	req, err := f.newRequest(ctx, "create", tenant, in.Name, "", in.Family, in.License, in.Description, in.Faces)
	if err != nil {
		return errResult(err.Error())
	}
	return f.save(ctx, "create", tenant, req, in.Promote == nil || *in.Promote)
}

func (f *FontDef) execFork(ctx context.Context, tenant string, in fontDefInput) tools.Result {
	if r := validFontName("fork", in.Name); r != nil {
		return *r
	}
	var parent store.FontDefRow
	var err error
	if in.ParentDefID != "" {
		parent, err = f.Store.FontDefGet(ctx, tenant, in.ParentDefID)
		if err != nil {
			return notFoundOr("fork", "parent_def_id", in.ParentDefID, err)
		}
		if parent.Name != in.Name {
			return errResult(fmt.Sprintf("fork: parent_def_id %q is font %q, not %q", in.ParentDefID, parent.Name, in.Name))
		}
	} else {
		parent, err = f.Store.FontDefGetActive(ctx, tenant, in.Name)
		if err != nil {
			var nf *store.ErrNotFound
			if errors.As(err, &nf) {
				return errResult(fmt.Sprintf("fork: font %q has no active version to fork: pass parent_def_id, or create it", in.Name))
			}
			return errResult(fmt.Sprintf("fork: %s", err))
		}
	}
	var pb fontDefBody
	if err := json.Unmarshal(parent.Definition, &pb); err != nil {
		return errResult(fmt.Sprintf("fork: the parent's definition does not read: %v", err))
	}
	family, license, faces := pb.Family, pb.License, in.Faces
	if in.Family != "" {
		family = in.Family
	}
	if in.License != "" {
		license = in.License
	}
	if len(faces) == 0 {
		for _, fc := range pb.Faces {
			faces = append(faces, fontFaceInput{Weight: fc.Weight, Style: fc.Style, UnicodeRange: fc.UnicodeRange, SHA256: fc.SHA256})
		}
	}
	req, err := f.newRequest(ctx, "fork", tenant, in.Name, parent.DefID, family, license, in.Description, faces)
	if err != nil {
		return errResult(err.Error())
	}
	return f.save(ctx, "fork", tenant, req, in.Promote != nil && *in.Promote)
}

func (f *FontDef) execGet(ctx context.Context, tenant string, in fontDefInput) tools.Result {
	if in.DefID == "" && in.Name != "" {
		row, err := f.Store.FontDefGetActive(ctx, tenant, in.Name)
		if err != nil {
			return notFoundOr("get", "font", in.Name, err)
		}
		out := fontDefRowMap(row)
		out["active"] = true
		return okJSONResult(out)
	}
	if in.DefID == "" {
		return errResult("get: missing required field: def_id (or name)")
	}
	row, err := f.Store.FontDefGet(ctx, tenant, in.DefID)
	if err != nil {
		return notFoundOr("get", "def_id", in.DefID, err)
	}
	return okJSONResult(fontDefRowMap(row))
}

func (f *FontDef) execList(ctx context.Context, tenant string, in fontDefInput) tools.Result {
	if in.Name == "" {
		names, err := f.Store.FontDefListNames(ctx, tenant)
		if err != nil {
			return errResult(fmt.Sprintf("list: %s", err))
		}
		if names == nil {
			names = []store.FontDefNameSummary{}
		}
		used, err := f.Store.FontFileUsage(ctx, tenant)
		if err != nil {
			return errResult(fmt.Sprintf("list: %s", err))
		}
		res, _ := okJSONCount(map[string]any{"names": names, "used_bytes": used, "limit_bytes": fluid.MaxTenantFontBytes}, len(names))
		return res
	}
	rows, err := f.Store.FontDefListByName(ctx, tenant, in.Name)
	if err != nil {
		return errResult(fmt.Sprintf("list: %s", err))
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, fontDefRowMap(r))
	}
	res, _ := okJSONCount(map[string]any{"name": in.Name, "versions": out}, len(out))
	return res
}

func (f *FontDef) execRetire(ctx context.Context, tenant string, in fontDefInput) tools.Result {
	if in.DefID == "" {
		return errResult("retire: missing required field: def_id")
	}
	if in.Retired == nil {
		return errResult("retire: missing required field: retired (true|false)")
	}
	row, err := f.Store.FontDefGet(ctx, tenant, in.DefID)
	if err != nil {
		return notFoundOr("retire", "def_id", in.DefID, err)
	}
	if err := f.Store.FontDefSetRetired(ctx, tenant, in.DefID, *in.Retired); err != nil {
		return notFoundOr("retire", "def_id", in.DefID, err)
	}
	return okJSONResult(map[string]any{"def_id": in.DefID, "name": row.Name, "retired": *in.Retired})
}

func (f *FontDef) execPromote(ctx context.Context, tenant string, in fontDefInput) tools.Result {
	if in.DefID == "" {
		return errResult("promote: missing required field: def_id")
	}
	row, err := f.Store.FontDefGet(ctx, tenant, in.DefID)
	if err != nil {
		return notFoundOr("promote", "def_id", in.DefID, err)
	}
	var subject string
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		subject = p.Subject
	}
	if err := f.Store.FontDefSetActive(ctx, tenant, row.Name, row.DefID, subject); err != nil {
		return errResult(fmt.Sprintf("promote: %s", err))
	}
	return okJSONResult(map[string]any{"def_id": row.DefID, "name": row.Name, "promoted": true})
}

func (f *FontDef) execFace(ctx context.Context, tenant string, in fontDefInput) tools.Result {
	if !fontSHA256Pattern.MatchString(in.SHA256) {
		return errResult("face: sha256 is 64 lower-case hex digits")
	}
	file, err := f.Store.FontFileGet(ctx, tenant, in.SHA256)
	if err != nil {
		return notFoundOr("face", "sha256", in.SHA256, err)
	}
	return okJSONResult(map[string]any{"sha256": file.SHA256, "size": file.Size, "media_type": "font/woff2",
		"data": base64.StdEncoding.EncodeToString(file.Data)})
}

func fontDefRowMap(row store.FontDefRow) map[string]any {
	return map[string]any{
		"def_id":         row.DefID,
		"name":           row.Name,
		"version":        row.Version,
		"parent_def_id":  row.ParentDefID,
		"description":    row.Description,
		"content_sha256": row.ContentSHA256,
		"created_at":     row.CreatedAt.UTC().Format("2006-01-02T15:04:05.000000000Z"),
		"created_by":     row.CreatedBy,
		"retired":        row.Retired,
		"definition":     json.RawMessage(row.Definition),
	}
}

func mintFontDefID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "fnt_" + hex.EncodeToString(b[:])
}
