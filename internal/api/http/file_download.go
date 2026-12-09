package http

import (
	"context"
	"errors"
	"net/http"
	"os"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// The two file downloads, shared by every transport (RFC HS P4): the HTTP
// routes (handleRunInboxFile, handleVolumeFile) and the gRPC
// DownloadRunInboxFile / DownloadVolumeFile RPCs call the same openers, so
// who may read what, the opaque not-found, the audit and the private copy a
// writer is served cannot differ between them.

func fileDownloadRefused(kind connector.FileDownloadErrorKind, code, msg string) *connector.FileDownloadError {
	return &connector.FileDownloadError{Kind: kind, Code: code, Msg: msg}
}

// opaqueFileNotFound is every refusal of a volume file: the missing file's
// own answer.
func opaqueFileNotFound() *connector.FileDownloadError {
	return fileDownloadRefused(connector.FileDownloadNotFound, "not_found", opaqueNotFoundText)
}

// downloadBody is what a FileDownload's Body reads: the opened (or copied)
// file, and on Close whatever the opener held, such as the run tree's inbox.
type downloadBody struct {
	*os.File
	release func()
}

func (b *downloadBody) Close() error {
	err := b.File.Close()
	if b.release != nil {
		b.release()
	}
	return err
}

// newFileDownload is hf as a FileDownload: typed only from
// inboxDownloadTypes, so no transport hands a client a type a browser runs.
// The download owns hf.f and release from here on.
func newFileDownload(hf *hashedFile, name, mediaType, origin string, release func()) *connector.FileDownload {
	return &connector.FileDownload{
		Name: name, MediaType: inboxDownloadType(mediaType), Origin: origin,
		SHA256: hf.digest, Size: hf.size, ModTime: hf.mod,
		Body: &downloadBody{File: hf.f, release: release},
	}
}

// DownloadRunInboxFile is the connector's inbox download: what GET
// /v1/runs/{run_id}/inbox/{path...} serves. The route's gate and the RPC's
// ask the same type-level question (read run:*); the run's own gate is in
// openInboxDownload.
func (s *Server) DownloadRunInboxFile(ctx context.Context, req connector.FileDownloadRequest) (*connector.FileDownload, error) {
	return s.openInboxDownload(ctx, req)
}

// DownloadVolumeFile is the connector's volume download: the route's own
// ACL question first (read volume:<name>, which the HTTP gate asks before
// handleVolumeFile and no RPC gate can, the name being in the request), a
// deny answered as the missing file is, then openVolumeDownload.
func (s *Server) DownloadVolumeFile(ctx context.Context, req connector.FileDownloadRequest) (*connector.FileDownload, error) {
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		err := s.aclAdmit(ctx, p, authz.Surface{Action: "read", Type: "volume", Name: req.Volume})
		var denied *errACLDenied
		switch {
		case errors.As(err, &denied) && denied.unavailable:
			return nil, fileDownloadRefused(connector.FileDownloadUnavailable, "acl_unavailable", "access control could not be evaluated; retry")
		case err != nil:
			return nil, opaqueFileNotFound()
		}
	}
	return s.openVolumeDownload(ctx, req)
}

// writeFileDownloadError answers a refused download over HTTP.
func writeFileDownloadError(w http.ResponseWriter, err error) {
	var de *connector.FileDownloadError
	if !errors.As(err, &de) {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	status := http.StatusInternalServerError
	switch de.Kind {
	case connector.FileDownloadNotFound:
		status = http.StatusNotFound
	case connector.FileDownloadBadRequest:
		status = http.StatusBadRequest
	case connector.FileDownloadTooLarge:
		status = http.StatusRequestEntityTooLarge
	case connector.FileDownloadUnavailable:
		status = http.StatusServiceUnavailable
	}
	writeJSONError(w, status, de.Code, de.Msg)
}
