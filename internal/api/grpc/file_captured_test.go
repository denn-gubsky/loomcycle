package grpc

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// A file_captured frame carries what the runtime kept, so a gRPC client sees
// the same record the SSE stream and the transcript do.
func TestEventToProto_FileCapturedCarriesTheRecord(t *testing.T) {
	out := eventToProto(providers.Event{Type: providers.EventFileCaptured, File: &providers.FileCapturedInfo{
		Ref: "volume:inbox:documents/a.pdf", MediaType: "application/pdf", Size: 1234,
		SHA256: "ab12", Origin: "mcp:ms365/get", RunID: "run-2",
	}})
	f := out.GetFile()
	if out.GetType() != "file_captured" || f == nil {
		t.Fatalf("event = %+v", out)
	}
	if f.GetRef() != "volume:inbox:documents/a.pdf" || f.GetMediaType() != "application/pdf" || f.GetSize() != 1234 ||
		f.GetSha256() != "ab12" || f.GetOrigin() != "mcp:ms365/get" || f.GetRunId() != "run-2" {
		t.Errorf("file = %+v", f)
	}
	if eventToProto(providers.Event{Type: providers.EventText, Text: "hi"}).GetFile() != nil {
		t.Error("a text frame carries a file")
	}
}

// A file_stored frame names the lasting copy and the route to fetch it, so a
// gRPC client can show the card the SSE stream and the transcript do.
func TestEventToProto_FileStoredCarriesTheVolumeCopyAndItsRoute(t *testing.T) {
	out := eventToProto(providers.Event{Type: providers.EventFileStored, File: &providers.FileCapturedInfo{
		Ref: "volume:docs:board/minutes.pdf", MediaType: "application/pdf", Size: 48211, SHA256: "cd34", RunID: "run-3",
		Volume: "docs", Path: "board/minutes.pdf", From: "volume:inbox:rendered/minutes.pdf", Op: "keep",
		DownloadPath: "/v1/volumes/docs/files/board/minutes.pdf",
	}})
	f := out.GetFile()
	if out.GetType() != "file_stored" || f == nil {
		t.Fatalf("event = %+v", out)
	}
	if f.GetRef() != "volume:docs:board/minutes.pdf" || f.GetMediaType() != "application/pdf" || f.GetSize() != 48211 ||
		f.GetSha256() != "cd34" || f.GetRunId() != "run-3" || f.GetVolume() != "docs" || f.GetPath() != "board/minutes.pdf" ||
		f.GetFrom() != "volume:inbox:rendered/minutes.pdf" || f.GetOp() != "keep" ||
		f.GetDownloadPath() != "/v1/volumes/docs/files/board/minutes.pdf" {
		t.Errorf("file = %+v", f)
	}
}

// A folder copy's summary frame carries the count of the files it did not
// report one by one (more_files), as the SSE frame does.
func TestEventToProto_FileStoredSummaryCarriesMoreFiles(t *testing.T) {
	out := eventToProto(providers.Event{Type: providers.EventFileStored, File: &providers.FileCapturedInfo{
		Ref: "volume:docs:in/batch/", Size: 9000, RunID: "run-3", Volume: "docs", Path: "in/batch",
		From: "volume:inbox:batch/", Op: "copy", MoreFiles: 250,
	}})
	f := out.GetFile()
	if f == nil || f.GetMoreFiles() != 250 || f.GetRef() != "volume:docs:in/batch/" || f.GetSize() != 9000 ||
		f.GetSha256() != "" || f.GetDownloadPath() != "" {
		t.Errorf("file = %+v", f)
	}
}
