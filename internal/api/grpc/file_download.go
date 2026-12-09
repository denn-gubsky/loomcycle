package grpc

import (
	"context"
	"errors"
	"io"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// downloadChunkBytes is the most data one FileDownloadChunk carries: well
// under the default 4 MiB receive limit of every gRPC client.
const downloadChunkBytes = 64 << 10

// DownloadRunInboxFile streams one inbox file (RFC HS P4), the twin of GET
// /v1/runs/{run_id}/inbox/{path...}. The connector decides and opens it
// through the code the HTTP route uses; this only streams what it opened.
func (s *Server) DownloadRunInboxFile(req *loomcyclepb.DownloadRunInboxFileRequest, stream googlegrpc.ServerStreamingServer[loomcyclepb.FileDownloadChunk]) error {
	return s.streamDownload(stream, "DownloadRunInboxFile", req.GetOffset(), req.GetLength(),
		func(ctx context.Context) (*connector.FileDownload, error) {
			return s.connector.DownloadRunInboxFile(ctx, connector.FileDownloadRequest{RunID: req.GetRunId(), Path: req.GetPath()})
		})
}

// DownloadVolumeFile streams one file of a named volume (RFC HS S2, P4), the
// twin of GET /v1/volumes/{volume}/files/{path...}. The connector asks the
// caller's access rules read volume:<name> (the HTTP route's gate question,
// which this RPC's gate cannot ask before the request is read), then decides
// and opens the file through the code the route uses.
func (s *Server) DownloadVolumeFile(req *loomcyclepb.DownloadVolumeFileRequest, stream googlegrpc.ServerStreamingServer[loomcyclepb.FileDownloadChunk]) error {
	return s.streamDownload(stream, "DownloadVolumeFile", req.GetOffset(), req.GetLength(),
		func(ctx context.Context) (*connector.FileDownload, error) {
			return s.connector.DownloadVolumeFile(ctx, connector.FileDownloadRequest{Volume: req.GetVolume(), Path: req.GetPath()})
		})
}

// streamDownload opens the file, sends its info, then the range asked for in
// downloadChunkBytes pieces.
func (s *Server) streamDownload(stream googlegrpc.ServerStreamingServer[loomcyclepb.FileDownloadChunk], rpc string,
	offset, length int64, open func(context.Context) (*connector.FileDownload, error)) error {
	if s.connector == nil {
		return status.Error(codes.Unavailable, "connector not wired")
	}
	if offset < 0 || length < 0 {
		return status.Error(codes.InvalidArgument, rpc+": offset and length must not be negative")
	}
	d, err := open(stream.Context())
	if err != nil {
		return fileDownloadStatus(rpc, err)
	}
	defer d.Body.Close()
	if offset > 0 && offset >= d.Size {
		return status.Errorf(codes.OutOfRange, "%s: offset %d is past the file's %d bytes", rpc, offset, d.Size)
	}
	if length == 0 || length > d.Size-offset {
		length = d.Size - offset
	}
	if err := stream.Send(&loomcyclepb.FileDownloadChunk{Info: &loomcyclepb.FileDownloadInfo{
		Name: d.Name, MediaType: d.MediaType, Size: d.Size, Sha256: d.SHA256, Origin: d.Origin,
		ModifiedAt: d.ModTime.UnixNano(), Offset: offset, Length: length,
	}}); err != nil {
		return err
	}
	if _, err := d.Body.Seek(offset, io.SeekStart); err != nil {
		return status.Errorf(codes.Unavailable, "%s: reading the file failed; try again", rpc)
	}
	body := io.LimitReader(d.Body, length)
	buf := make([]byte, downloadChunkBytes)
	for {
		n, rerr := io.ReadFull(body, buf)
		if n > 0 {
			if err := stream.Send(&loomcyclepb.FileDownloadChunk{Data: buf[:n]}); err != nil {
				return err
			}
		}
		switch {
		case rerr == nil:
		case errors.Is(rerr, io.EOF), errors.Is(rerr, io.ErrUnexpectedEOF):
			return nil
		default:
			return status.Errorf(codes.Unavailable, "%s: reading the file failed; try again", rpc)
		}
	}
}

// fileDownloadStatus is a refused download as a gRPC status, the HTTP
// statuses' counterparts, with the wire code as ErrorInfo.reason.
func fileDownloadStatus(rpc string, err error) error {
	var de *connector.FileDownloadError
	if !errors.As(err, &de) {
		return status.Errorf(codes.Internal, "%s: %v", rpc, err)
	}
	code := codes.Internal
	switch de.Kind {
	case connector.FileDownloadNotFound:
		code = codes.NotFound
	case connector.FileDownloadBadRequest:
		code = codes.InvalidArgument
	case connector.FileDownloadTooLarge:
		code = codes.ResourceExhausted
	case connector.FileDownloadUnavailable:
		code = codes.Unavailable
	}
	return statusWithReason(code, de.Code, de.Msg)
}
