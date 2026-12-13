package docremote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// Remote is one kind of outside copy a local document can be bound to (RFC IC
// 3.1): a peer loomcycle today; a git repository, a Skybits document and a
// Google Doc in later phases. Every kind answers the same four calls, and
// declares through Capabilities which of them it can serve and how a sync
// reconciles with it.
type Remote interface {
	// Kind is the document source kind (config.DocumentSourceKind*).
	Kind() string
	// Capabilities says what this kind can do.
	Capabilities() Capabilities
	// Resolve finds the remote document a reference names.
	Resolve(ctx context.Context, loc Locator) (Reference, error)
	// Read returns the remote document's text and its revision.
	Read(ctx context.Context, loc Locator) (Content, error)
	// Write replaces the remote document's text, given the revision the writer
	// last saw; a kind that can, refuses the write when the remote moved since.
	// It returns the revision the write landed at.
	Write(ctx context.Context, loc Locator, c Content, lastSeen string) (string, error)
	// Changes lists what changed since cursor, and the cursor to ask next.
	Changes(ctx context.Context, loc Locator, cursor string) (ChangeSet, error)
}

// Capabilities is what a remote kind declares.
type Capabilities struct {
	// KeyedChunks: the kind reconciles keyed chunks and their statements by
	// natural_key (the peer bridge of RFC CE), through KeyedPeer.
	KeyedChunks bool `json:"keyed_chunks"`
	// Text: the kind exchanges the whole document as Markdown (Read, Write).
	Text bool `json:"text"`
	// ConditionalWrite: Write refuses when the remote moved past lastSeen.
	ConditionalWrite bool `json:"conditional_write"`
	// ChangeCursor: Changes is served.
	ChangeCursor bool `json:"change_cursor"`
}

// Locator names a remote document: the binding's remote reference, and for a
// peer loomcycle the scope it is read in there.
type Locator struct {
	Ref   string
	Scope string
}

// Reference is a resolved remote document.
type Reference struct {
	DocumentID  string
	RootChunkID string
}

// Content is a remote document's text and the revision it was read or
// written at.
type Content struct {
	Text     string
	Revision string
}

// ChangeSet is one page of Changes.
type ChangeSet struct {
	Changes []Change
	Next    string
}

// Change names one remote document that changed and its new revision.
type Change struct {
	Ref      string
	Revision string
}

// ErrNotSupported is returned by a call the kind's Capabilities do not offer.
var ErrNotSupported = errors.New("remote document source: not supported by this kind")

// KeyedPeer is a Remote that also reconciles keyed chunks op by op, as the
// peer bridge does: Do proxies one Document op to the peer.
type KeyedPeer interface {
	Remote
	Do(ctx context.Context, payload map[string]any) (json.RawMessage, error)
}

// KindLoomcycle is the kind of a peer loomcycle (config.DocumentSourceKindLoomcycle;
// spelt here too so this package does not import config).
const KindLoomcycle = "loomcycle"

var _ KeyedPeer = (*Client)(nil)

// Kind is a peer loomcycle.
func (c *Client) Kind() string { return KindLoomcycle }

// Capabilities: a peer reconciles keyed chunks and reads as text. It has no
// document revision to write against, and no change cursor.
func (c *Client) Capabilities() Capabilities {
	return Capabilities{KeyedChunks: true, Text: true}
}

// Resolve asks the peer for the document at loc. The request is the one the
// peer bridge has always sent, so a peer sees no difference. A document the
// peer does not name comes back as an empty Reference, not an error.
func (c *Client) Resolve(ctx context.Context, loc Locator) (Reference, error) {
	raw, err := c.Do(ctx, map[string]any{"op": "get_document", "path": loc.Ref, "scope": loc.Scope})
	if err != nil {
		return Reference{}, err
	}
	var doc struct {
		DocumentID  string `json:"document_id"`
		RootChunkID string `json:"root_chunk_id"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return Reference{}, nil
	}
	return Reference{DocumentID: doc.DocumentID, RootChunkID: doc.RootChunkID}, nil
}

// Read returns the peer document as clean Markdown. A peer document has no
// revision of its own, so the revision is the text's SHA-256: equal text,
// equal revision.
func (c *Client) Read(ctx context.Context, loc Locator) (Content, error) {
	ref, err := c.Resolve(ctx, loc)
	if err != nil {
		return Content{}, err
	}
	if ref.DocumentID == "" {
		return Content{}, fmt.Errorf("remote document source: no document at %s", loc.Ref)
	}
	raw, err := c.Do(ctx, map[string]any{"op": "export_md", "document_id": ref.DocumentID, "scope": loc.Scope, "include_metadata": false})
	if err != nil {
		return Content{}, err
	}
	var out struct {
		Markdown string `json:"markdown"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return Content{}, fmt.Errorf("remote document source: decode export_md: %w", err)
	}
	sum := sha256.Sum256([]byte(out.Markdown))
	return Content{Text: out.Markdown, Revision: "sha256:" + hex.EncodeToString(sum[:])}, nil
}

// Write is not served: a peer is written chunk by chunk through Do.
func (c *Client) Write(context.Context, Locator, Content, string) (string, error) {
	return "", ErrNotSupported
}

// Changes is not served: a peer keeps no change cursor for a binding.
func (c *Client) Changes(context.Context, Locator, string) (ChangeSet, error) {
	return ChangeSet{}, ErrNotSupported
}
