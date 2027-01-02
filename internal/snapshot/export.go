package snapshot

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// Export serialises a snapshot envelope to canonical JSON bytes
// suitable for writing to disk + restoring on a different host.
// Wrapper around json.Marshal that documents the wire-export contract.
//
// The canonical form is:
//   - Compact (no indentation; smallest wire payload)
//   - UTF-8 encoded
//   - Stable field ordering per the Envelope struct's field
//     declaration order (Go's encoding/json honours this)
//
// Operators wanting a pretty-printed export for human inspection
// can pipe through `jq` or set up their own ExportPretty wrapper —
// the canonical form is what the restore path consumes, so keep it
// minimal.
//
// Export stamps an additive "sha256:<hex>" Checksum over the canonical
// Sections bytes (exp7 I4) so Restore can detect a truncated/tampered body
// before touching the store. It remains backward-compatible — Restore only
// verifies the digest when present, so older readers and older snapshots are
// unaffected. The sections, which are nearly all of the document, are
// serialised once: the document is written around their bytes. Transport-level
// integrity (Content-Length, the snapshots table's byte_size, signed transfer)
// still applies on top.
func Export(env *Envelope) ([]byte, error) {
	if env == nil {
		return nil, fmt.Errorf("snapshot export: nil envelope")
	}
	sectionBytes, err := json.Marshal(env.Sections)
	if err != nil {
		return nil, fmt.Errorf("snapshot export: marshal sections: %w", err)
	}
	// The rest of the Envelope, in its field order. The result is what
	// json.Marshal writes for the whole of it (TestExport_IsTheMarshalledEnvelope).
	head, err := json.Marshal(struct {
		SchemaVersion int       `json:"schema_version"`
		CreatedAt     time.Time `json:"created_at"`
	}{env.SchemaVersion, env.CreatedAt})
	if err != nil {
		return nil, fmt.Errorf("snapshot export: marshal: %w", err)
	}
	head = append(head[:len(head)-1], `,"sections":`...)
	tail := `,"checksum":"` + sectionChecksum(sectionBytes) + `"}`
	return bytes.Join([][]byte{head, sectionBytes, []byte(tail)}, nil), nil
}

// sectionChecksum returns the canonical "sha256:<hex>" digest of the given
// section bytes. Shared by Export (stamp) and Restore (verify).
func sectionChecksum(sectionBytes []byte) string {
	sum := sha256.Sum256(sectionBytes)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Stored gives back the envelope of a row the snapshots table returned, with a
// checksum that fits its bytes. Postgres keeps the envelope as JSONB, which
// writes the same JSON with other spacing and key order, so the checksum
// Export stamped over the original bytes no longer fits and every restore of a
// stored snapshot was refused. The database vouches for its own rows; the new
// checksum covers the envelope from here on, an exported file included.
//
// An envelope whose checksum fits, or that has none, comes back as it is.
func Stored(raw []byte) ([]byte, error) {
	var env map[string]json.RawMessage
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("stored snapshot: parse envelope: %w", err)
	}
	var sum string
	if c, ok := env["checksum"]; ok {
		if err := json.Unmarshal(c, &sum); err != nil {
			return nil, fmt.Errorf("stored snapshot: parse checksum: %w", err)
		}
	}
	if sum == "" || sum == sectionChecksum(env["sections"]) {
		return raw, nil
	}
	// Marshal compacts a RawMessage, here as it will inside the envelope.
	sections, err := json.Marshal(env["sections"])
	if err != nil {
		return nil, fmt.Errorf("stored snapshot: %w", err)
	}
	env["sections"] = sections
	if env["checksum"], err = json.Marshal(sectionChecksum(sections)); err != nil {
		return nil, fmt.Errorf("stored snapshot: %w", err)
	}
	return json.Marshal(env)
}

// ExportPretty produces indented JSON for human inspection. Used by
// the CLI's `loomcycle snapshot get --pretty` flag. NOT the canonical
// restore artifact — restoration consumes Export's compact output.
//
// It clears the integrity Checksum on its copy. Restore (exp7 I4) verifies
// the digest against the "sections" bytes exactly as they appear in the
// document, but json.MarshalIndent re-indents the nested "sections" object —
// so a checksum stamped over the compact bytes (which every Capture/Export
// envelope carries) no longer matches the indented bytes, and Restore would
// reject the pretty document as "truncated or tampered". A pretty doc
// therefore carries no checksum: if one is ever fed to Restore it skips
// verification (additive) instead of failing on a digest that cannot survive
// re-indentation.
func ExportPretty(env *Envelope) ([]byte, error) {
	if env == nil {
		return nil, fmt.Errorf("snapshot export pretty: nil envelope")
	}
	out := *env
	out.Checksum = ""
	b, err := json.MarshalIndent(&out, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("snapshot export pretty: marshal: %w", err)
	}
	return b, nil
}
