package connector

import (
	"io"
	"time"
)

// FileDownloadRequest names one file to download (RFC HS P4): a file of a
// run's inbox (RunID) or of a named volume (Volume), at Path relative to its
// root. GET /v1/runs/{run_id}/inbox/{path...}, GET /v1/volumes/{volume}/files/
// {path...} and the gRPC DownloadRunInboxFile / DownloadVolumeFile RPCs.
type FileDownloadRequest struct {
	RunID  string
	Volume string
	Path   string
	// HeadOnly is HTTP HEAD: the decision and the description, with no bytes
	// sent, so no download is recorded.
	HeadOnly bool
}

// FileDownload is a file the caller may read, opened and hashed. Body reads
// exactly the bytes SHA256 names; the caller closes it, which also releases
// anything the download held (a run tree's inbox).
type FileDownload struct {
	// Name is the file's base name.
	Name string
	// MediaType is the type the file is served as: one a browser never runs
	// (anything else is application/octet-stream).
	MediaType string
	// Origin is the producer the runtime recorded for these bytes, or
	// "unknown" when no record vouches for them.
	Origin  string
	SHA256  string
	Size    int64
	ModTime time.Time
	Body    io.ReadSeekCloser
}

// FileDownloadErrorKind classifies a refused download; each transport maps it
// to its own status.
type FileDownloadErrorKind int

const (
	// FileDownloadNotFound: no such run, volume or file, or one the caller
	// may not read — the same answer, so the download is no oracle.
	FileDownloadNotFound FileDownloadErrorKind = iota + 1
	// FileDownloadBadRequest: the path is not a plain relative path.
	FileDownloadBadRequest
	// FileDownloadTooLarge: a file the caller may read only through a
	// private copy is over the copy cap (LOOMCYCLE_FILE_MAX_BYTES).
	FileDownloadTooLarge
	// FileDownloadUnavailable: the file changed while it was read, reading
	// failed, access control could not be evaluated, or the download could
	// not be recorded; try again.
	FileDownloadUnavailable
)

// FileDownloadError is a refused download: Code is the wire code, Msg the
// reason.
type FileDownloadError struct {
	Kind FileDownloadErrorKind
	Code string
	Msg  string
}

func (e *FileDownloadError) Error() string { return e.Msg }
