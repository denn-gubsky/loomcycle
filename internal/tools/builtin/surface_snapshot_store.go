package builtin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// snapshotStoreTarget is the chunk a snapshot's picture is written to
// (RFC IE §4.5).
type snapshotStoreTarget struct {
	Scope   string `json:"scope"`
	ChunkID string `json:"chunk_id"`
}

// parseSnapshotStore reads the call's store: {document: {scope, chunk_id}}.
// None is nil.
func parseSnapshotStore(raw json.RawMessage) (*snapshotStoreTarget, tools.Result, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, tools.Result{}, true
	}
	var in struct {
		Document *snapshotStoreTarget `json:"document"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || in.Document == nil {
		return nil, workspaceRefusal("invalid_argument", "store is {document: {scope, chunk_id}}"), false
	}
	t := in.Document
	if t.ChunkID == "" || len(t.ChunkID) > 128 {
		return nil, workspaceRefusal("invalid_argument", "store.document needs chunk_id, the chunk the picture becomes the asset of"), false
	}
	switch t.Scope {
	case "", "agent", "user", "tenant":
	default:
		return nil, workspaceRefusal("invalid_argument", "store.document.scope is agent, user or tenant"), false
	}
	return t, tools.Result{}, true
}

// storeSnapshot writes the picture as the chunk's asset. It runs the
// Document tool's set_asset through the run's dispatcher and its tool-use
// hooks, as the model's own call would: the Document grant, the scope,
// the rules on the chunk, the asset cap and any hook all apply, and there
// is no path around them. A refusal is returned as {code, message}; the
// picture is not refused with it.
func (s *Surface) storeSnapshot(ctx context.Context, t snapshotStoreTarget, png []byte) (map[string]any, map[string]any) {
	disp := tools.DispatcherFromCtx(ctx)
	if disp == nil {
		return nil, map[string]any{"code": "not_granted", "message": "this run has no Document tool to store the picture with"}
	}
	in := map[string]any{"op": "set_asset", "id": t.ChunkID, "media_type": "image/png",
		"data": base64.StdEncoding.EncodeToString(png), "filename": "snapshot.png"}
	if t.Scope != "" {
		in["scope"] = t.Scope
	}
	raw, _ := json.Marshal(in)
	res := tools.ExecuteHooked(ctx, disp, (&Document{}).Name(), raw)
	if res.IsError {
		code := "refused"
		if res.Error != nil && res.Error.Category != "" {
			code = string(res.Error.Category)
		}
		msg := res.Text
		if len(msg) > 1000 {
			msg = msg[:1000]
		}
		return nil, map[string]any{"code": code, "message": msg}
	}
	var chunk struct {
		ID       string `json:"id"`
		Revision int    `json:"revision"`
	}
	if err := json.Unmarshal([]byte(res.Text), &chunk); err != nil {
		return nil, map[string]any{"code": "internal", "message": fmt.Sprintf("the Document tool's answer is unreadable: %v", err)}
	}
	scope := t.Scope
	if scope == "" {
		scope = "user" // the Document tool's default
	}
	return map[string]any{"scope": scope, "chunk_id": t.ChunkID, "revision": chunk.Revision}, nil
}
