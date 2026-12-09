package http

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/dynvol"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

// GET (and HEAD) /v1/volumes/{volume}/files/{path...} — one file of a named
// volume, after the run that wrote it has ended (RFC HS S2).
//
// Which volumes (D5): a dynamic volume (VolumeDef) of the caller's own tenant
// at its derived path, or a static volume whose config entry says
// downloads: true. Never the dynamic_root volume or one holding it, never an
// ephemeral volume, never the inbox (that is the inbox route).
//
// Who (D1, D6): the file's writer, and operators. The writer is the subject
// the file's live provenance row names (written_by, or uploaded_by for a
// person's upload carried by a keep): live meaning the row's sha256 is the
// file's current one, so a file changed by any other path has no writer. An
// admin may read any file; a tenant operator any file of its tenant's dynamic
// volumes, and in a static volume (shared by every tenant) only a file whose
// live row is its own tenant's. A file with no live row is an operator's
// only, and in a static volume an admin's only.
//
// Everyone else is told what a missing file tells them: the route's ACL deny
// (authz DeniesAsNotFound), a missing volume, a volume not opened to
// downloads, a missing file and a file the caller may not read all answer
// the same 404, so the route is no oracle of what exists.

// downloadVolume is a volume the route may serve from.
type downloadVolume struct {
	name, root string
	static     bool
}

// downloadableVolume resolves name for a caller of tenant: the static entry
// when one has the name (whether or not it is open to downloads: a static
// name is never also looked up as a dynamic one, as lookup.VolumeDef orders
// them), else the tenant's own dynamic volume. ok false is the not-found;
// err a store fault.
func (s *Server) downloadableVolume(ctx context.Context, tenant, name string) (downloadVolume, bool, error) {
	cfg := s.cfg()
	if static, served := builtin.StaticVolumeDownloads(cfg, name); static {
		if !served {
			return downloadVolume{}, false, nil
		}
		return downloadVolume{name: name, root: cfg.Volumes[name].Path, static: true}, true, nil
	}
	dynRoot, ok := builtin.DynamicVolumeRoot(cfg)
	if !ok || s.store == nil || dynvol.ValidName(name) != nil || dynvol.ValidTenant(tenant) != nil {
		return downloadVolume{}, false, nil
	}
	row, err := s.store.VolumeDefGetByName(ctx, tenant, name)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return downloadVolume{}, false, nil
		}
		return downloadVolume{}, false, err
	}
	// The row's path is runtime-written, but it is still only served where
	// the runtime derives it: inside the dynamic root, under the tenant's own
	// segment, at the volume's name.
	stored, _ := decodeVolumeDefBody(row.Definition)
	got, gerr := dynvol.UnderResolvedRoot(dynRoot, stored)
	want, werr := dynvol.UnderResolvedRoot(dynRoot, dynvol.DerivedPath(dynRoot, tenant, name))
	if stored == "" || gerr != nil || werr != nil || got != want {
		return downloadVolume{}, false, nil
	}
	return downloadVolume{name: name, root: want}, true, nil
}

// VolumeDownloadsClosed reports whether name is a static volume this route
// does not serve from (no downloads: true), on the live config. The File
// tool asks it to leave a file_stored event without a download_path, so the
// event never names a link the route answers 404 (RFC HS).
func (s *Server) VolumeDownloadsClosed(name string) bool {
	static, served := builtin.StaticVolumeDownloads(s.cfg(), name)
	return static && !served
}

// volumeRelPath is inboxRelPath, and no control character either.
func volumeRelPath(p string) (string, bool) {
	if strings.IndexFunc(p, func(c rune) bool { return c < 0x20 || c == 0x7f }) >= 0 {
		return "", false
	}
	return inboxRelPath(p)
}

// mayDownloadVolumeFile is who may read a volume file (RFC HS D1, D6). row
// is the file's provenance row in the caller's tenant and live whether it
// hashes to the file now.
func mayDownloadVolumeFile(p auth.Principal, hasP, static bool, row store.FileProvenanceRow, live bool) bool {
	if !hasP || p.Legacy || auth.HasScope(p.Scopes, auth.ScopeAdmin) {
		return true
	}
	if !auth.OwnRowsOnly(p, hasP) {
		// A tenant operator: the dynamic volume is its own tenant's (looked
		// up under it); a static one is every tenant's, so only its own
		// tenant's files there.
		return !static || (live && row.TenantID == p.TenantID)
	}
	if !live || p.Subject == "" || row.TenantID != p.TenantID {
		return false
	}
	return row.WrittenBy == p.Subject ||
		(row.Source == store.FileProvenanceSourceClient && row.UploadedBy == p.Subject)
}

// hashDecides reports whether mayDownloadVolumeFile's answer for p rests on
// the file's hash: everyone but an admin, and a tenant operator in its own
// tenant's dynamic volume, who may read any file there.
func hashDecides(p auth.Principal, hasP, static bool) bool {
	if !hasP || p.Legacy || auth.HasScope(p.Scopes, auth.ScopeAdmin) {
		return false
	}
	return auth.OwnRowsOnly(p, hasP) || static
}

// volumeFileCopyMax is the most copyHashed keeps to serve: the per-file cap
// of a kept file (LOOMCYCLE_FILE_MAX_BYTES), which is the most a run's keep,
// copy or render writes.
func (s *Server) volumeFileCopyMax() int64 {
	if n := s.cfg().Env.FileMaxBytes; n > 0 {
		return n
	}
	return config.FileMaxBytesDefault
}

// handleVolumeFile serves the route. Its gate has asked read volume:<name>
// already (authz volumeFileAsk, a deny answered as not found).
func (s *Server) handleVolumeFile(w http.ResponseWriter, r *http.Request) {
	d, err := s.openVolumeDownload(r.Context(), connector.FileDownloadRequest{
		Volume: r.PathValue("volume"), Path: r.PathValue("path"), HeadOnly: r.Method == http.MethodHead,
	})
	if err != nil {
		writeFileDownloadError(w, err)
		return
	}
	defer d.Body.Close()
	serveDownload(w, r, d)
}

// openVolumeDownload decides whether the caller may read the file and opens
// it: every transport's volume download, after its ACL question.
func (s *Server) openVolumeDownload(ctx context.Context, req connector.FileDownloadRequest) (*connector.FileDownload, error) {
	rel, ok := volumeRelPath(req.Path)
	if !ok {
		return nil, fileDownloadRefused(connector.FileDownloadBadRequest, "bad_request", "the path must name a file inside the volume: reports/a.pdf, with no \"..\", leading \"/\", hidden segment or control character")
	}
	p, hasP := auth.PrincipalFromContext(ctx)
	tenant := p.TenantID
	vol, ok, err := s.downloadableVolume(ctx, tenant, req.Volume)
	if err != nil {
		slog.ErrorContext(ctx, "volume file: reading the volume failed", "tenant", tenant, "err", err)
		return nil, errors.New("volume file: the volume could not be read")
	}
	if !ok {
		return nil, opaqueFileNotFound()
	}
	root, err := os.OpenRoot(vol.root)
	if err != nil {
		return nil, opaqueFileNotFound()
	}
	defer root.Close()

	// The file is hashed before anything is decided: the writer is known
	// only by a row bound to the bytes. A caller who may not read the file
	// is told not found whatever the read found.
	//
	// Where the answer rests on the hash (a member, or a tenant operator in a
	// shared static volume), the bytes are served from a private copy made
	// while hashing: an in-place write between the decision and the serve
	// must not hand over bytes the row does not vouch for. A caller who may
	// read any file of the volume is served the file itself.
	var hf *hashedFile
	var herr error
	row, found, err := s.volumeProvenance(ctx, tenant, vol.name, rel)
	if err != nil {
		slog.ErrorContext(ctx, "volume file: reading the file's provenance failed", "tenant", tenant, "err", err)
		return nil, errors.New("volume file: the file's record could not be read")
	}
	hashed := hashDecides(p, hasP, vol.static)
	if hashed && !mayDownloadVolumeFile(p, hasP, vol.static, row, found) {
		// Not allowed even if the file still hashes to its row: answered
		// before the file is opened, so a refusal neither reads nor copies
		// it, and takes no longer for a large file than for a missing one.
		return nil, opaqueFileNotFound()
	}
	if hashed {
		hf, herr = copyHashed(root, rel, s.volumeFileCopyMax())
	} else {
		hf, herr = openHashed(root, rel)
	}
	served := false
	if hf != nil && hf.f != nil {
		defer func() {
			if !served {
				_ = hf.f.Close()
			}
		}()
	}
	live := found && (herr == nil || herr == errHashedTooLarge) && row.SHA256 == hf.digest
	if !mayDownloadVolumeFile(p, hasP, vol.static, row, live) {
		return nil, opaqueFileNotFound()
	}
	switch herr {
	case nil:
	case errHashedNoFile:
		return nil, opaqueFileNotFound()
	case errHashedTooLarge:
		return nil, fileDownloadRefused(connector.FileDownloadTooLarge, "file_too_large", "volume file: the file is larger than LOOMCYCLE_FILE_MAX_BYTES, the most this route copies to serve to its writer; an operator can download it")
	case errHashedChanged:
		return nil, fileDownloadRefused(connector.FileDownloadUnavailable, "unavailable", "volume file: the file changed while it was read; try again")
	default:
		return nil, fileDownloadRefused(connector.FileDownloadUnavailable, "unavailable", "volume file: reading the file failed; try again")
	}

	base := path.Base(rel)
	mediaType, origin := inbox.Sniff("", hf.head, base), "unknown"
	if live {
		origin = row.Source
		if row.MediaType != "" {
			mediaType = row.MediaType
		}
	}
	if !req.HeadOnly && s.tokenAudit != nil {
		ev := audit.Event{Action: "volume_file_downloaded", TargetName: "volume:" + vol.name, TargetTenant: tenant,
			VolumeFileBytes: hf.size, VolumeFileSHA256: hf.digest}
		if hasP {
			ev.ActorTenant, ev.ActorSubject, ev.ActorTokenSuffix = p.TenantID, p.Subject, p.TokenSuffix
		}
		if aerr := s.tokenAudit.Record(ev); aerr != nil {
			// A download is recorded or it is not served.
			slog.ErrorContext(ctx, "audit: a volume file download was refused because its record could not be written", "tenant", tenant, "err", aerr)
			return nil, fileDownloadRefused(connector.FileDownloadUnavailable, "audit_unavailable", auditUnavailableMessage)
		}
	}
	if s.volumeFileDecidedHook != nil {
		s.volumeFileDecidedHook()
	}
	served = true
	return newFileDownload(hf, base, mediaType, origin, nil), nil
}

// volumeProvenance is the provenance row of the file at rel in the caller's
// tenant, found false when there is none. It is live only while the file
// hashes to row.SHA256, which the caller checks.
func (s *Server) volumeProvenance(ctx context.Context, tenant, volume, rel string) (store.FileProvenanceRow, bool, error) {
	if s.store == nil {
		return store.FileProvenanceRow{}, false, nil
	}
	row, err := s.store.FileProvenanceGet(ctx, tenant, volume, rel)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return store.FileProvenanceRow{}, false, nil
		}
		return store.FileProvenanceRow{}, false, err
	}
	return row, true, nil
}
