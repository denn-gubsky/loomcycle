package workspacetest

import (
	"context"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/workerlink"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
)

// AttachBareWorker attaches a worker that only says hello and heartbeats:
// it reports the first worker's toolchains, the host engine and exactly
// labels, and serves no op. It stands for a worker without what a test
// needs to be missing (a label, a newer protocol) when the real worker
// always reports it. Returns the core's id for it; it detaches with the
// test.
func (h *Harness) AttachBareWorker(id string, labels []string) string {
	h.t.Helper()
	return h.AttachBareWorkerAt(id, labels, workspace.ProtocolVersion)
}

// AttachBareWorkerAt is AttachBareWorker for a worker that attaches with
// protocol, standing for a worker of an older release.
func (h *Harness) AttachBareWorkerAt(id string, labels []string, protocol uint32) string {
	h.t.Helper()
	t := h.t
	conn, err := grpc.NewClient(h.target, append(workerlink.DialOptions(), grpc.WithTransportCredentials(insecure.NewCredentials()))...)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(metadata.AppendToOutgoingContext(context.Background(), workspace.MDAuthorization, "Bearer "+token))
	t.Cleanup(func() { cancel(); _ = conn.Close() })
	att, err := workspacepb.NewWorkspaceServiceClient(conn).Attach(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hello := &workspacepb.Hello{WorkerId: id, ProtocolVersion: protocol, Engine: workspace.EngineHost, Capacity: 4,
		Toolchains: h.opt.Toolchains, Labels: labels}
	if err := att.Send(&workspacepb.WorkerMessage{Msg: &workspacepb.WorkerMessage_Hello{Hello: hello}}); err != nil {
		t.Fatal(err)
	}
	if _, err := att.Recv(); err != nil {
		t.Fatalf("attach bare worker %s: %v", id, err)
	}
	safego.Go(ctx, "workspacetest.bare-heartbeat", func() {
		tk := time.NewTicker(time.Second)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				if att.Send(&workspacepb.WorkerMessage{Msg: &workspacepb.WorkerMessage_Heartbeat{Heartbeat: &workspacepb.Heartbeat{}}}) != nil {
					return
				}
			}
		}
	})
	workerID := "tenant:" + h.tenant + "/" + id
	deadline := time.Now().Add(10 * time.Second)
	for {
		for _, w := range h.D.Workers() {
			if w.ID == workerID {
				return workerID
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for bare worker %s", id)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
