package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// The header and env values of an MCP server definition, and the headers of a
// hook's http body, may hold a literal secret. They are read and written by
// the rules of a trigger's user_credentials (trigger_def_read.go):
//
//   - A literal is answered to nobody: the key stays and the value reads
//     literalCredentialMask. The stored body and its content_sha256 are the
//     author's.
//   - A fork that sends the mask back keeps the stored value; the mask is
//     refused anywhere else.
//   - A literal goes on being sent only to where it was stored for, unless an
//     operator moves it. These bodies record no author, so what decides is the
//     destination, not who wrote the parent. Without this the mask would hide
//     nothing: any member could fork the definition to a url of its own.

// runPlaceholderRe matches a ${run.…} placeholder, with a default only when
// that default is itself made of references (each already reduced to ${r}) and
// auth-scheme words. A default holding any other text is a literal.
var runPlaceholderRe = regexp.MustCompile(`(?i)\$\{run\.[a-z0-9_.-]+(?::-(?:\s|bearer\b|basic\b|token\b|\$\{r\})*)?\}`)

// isLiteralDefValue is isLiteralCredential for a header or env value, which
// may also nest a reference in a run placeholder's default:
// ${run.credentials.jobs:-${LOOMCYCLE_TOKEN}}.
func isLiteralDefValue(v string) bool {
	v = credentialReferenceRe.ReplaceAllLiteralString(v, "${r}")
	return isLiteralCredential(runPlaceholderRe.ReplaceAllLiteralString(v, "${r}"))
}

// maskLiteralValues masks the literals in the string maps that fields name in
// a stored JSON object. ok is false for an object that cannot be read that
// far: a secret in it cannot be told from the rest, so it must not be answered.
func maskLiteralValues(obj json.RawMessage, fields ...string) (out json.RawMessage, ok bool) {
	return editFields(obj, fields, func(raw json.RawMessage) (json.RawMessage, bool) {
		var values map[string]string
		if json.Unmarshal(raw, &values) != nil {
			return nil, false
		}
		masked := false
		for k, v := range values {
			if isLiteralDefValue(v) {
				values[k] = literalCredentialMask
				masked = true
			}
		}
		if !masked {
			return raw, true
		}
		enc, err := json.Marshal(values)
		return enc, err == nil
	})
}

// editFields passes each named field of a JSON object through edit. The names
// are matched in any case, as the decoder that uses the definition does.
func editFields(obj json.RawMessage, fields []string, edit func(json.RawMessage) (json.RawMessage, bool)) (json.RawMessage, bool) {
	if len(obj) == 0 {
		return obj, true
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(obj, &top) != nil {
		return nil, false
	}
	for name, raw := range top {
		if !slices.ContainsFunc(fields, func(f string) bool { return strings.EqualFold(f, name) }) {
			continue
		}
		edited, ok := edit(raw)
		if !ok {
			return nil, false
		}
		top[name] = edited
	}
	enc, err := json.Marshal(top)
	return enc, err == nil
}

// readableMCPServerDefinition is a stored MCP server body as an answer shows
// it; null when it cannot be read.
func readableMCPServerDefinition(body json.RawMessage) json.RawMessage {
	out, ok := maskLiteralValues(body, "headers", "env")
	if !ok {
		return nil
	}
	return out
}

// readableHookDefinition is the same for a hook's body.headers.
func readableHookDefinition(def json.RawMessage) json.RawMessage {
	out, ok := editFields(def, []string{"body"}, func(body json.RawMessage) (json.RawMessage, bool) {
		return maskLiteralValues(body, "headers")
	})
	if !ok {
		return nil
	}
	return out
}

// settleMaskedValues puts the stored value back under each mask in sent and
// returns those keys, named under field.
func settleMaskedValues(field string, sent, stored map[string]string) ([]string, error) {
	var kept []string
	for _, k := range sortedKeysOf(sent) {
		if !strings.Contains(sent[k], literalCredentialMask) {
			continue
		}
		if sent[k] != literalCredentialMask || !isLiteralDefValue(stored[k]) {
			return nil, fmt.Errorf("%s.%s holds the mask an answer shows in place of a stored value, and there is no stored value to keep for it: send the value itself, or a \"$cred:<name>\" reference", field, k)
		}
		sent[k] = stored[k]
		kept = append(kept, field+"."+k)
	}
	return kept, nil
}

// literalKeys names the keys under field whose value is a literal.
func literalKeys(field string, values map[string]string) []string {
	var out []string
	for _, k := range sortedKeysOf(values) {
		if isLiteralDefValue(values[k]) {
			out = append(out, field+"."+k)
		}
	}
	return out
}

// settleMCPServerLiterals applies the write rules to def, the merge of overlay
// onto parent. parent is nil on a create.
func settleMCPServerLiterals(ctx context.Context, overlay json.RawMessage, def, parent *mcpServerOverlay, parentTenant string) error {
	if parent == nil {
		parent = &mcpServerOverlay{}
	}
	kept, err := settleMaskedValues("headers", def.Headers, parent.Headers)
	if err != nil {
		return err
	}
	keptEnv, err := settleMaskedValues("env", def.Env, parent.Env)
	if err != nil {
		return err
	}
	kept = append(kept, keptEnv...)
	// A map the overlay leaves out is the parent's, whole.
	var ov mcpServerOverlay
	if len(overlay) > 0 {
		if err := json.Unmarshal(overlay, &ov); err != nil {
			return fmt.Errorf("parse overlay: %w", err)
		}
	}
	if ov.Headers == nil {
		kept = append(kept, literalKeys("headers", def.Headers)...)
	}
	if ov.Env == nil {
		kept = append(kept, literalKeys("env", def.Env)...)
	}
	if def.URL == parent.URL && def.Command == parent.Command && slices.Equal(def.Args, parent.Args) {
		return nil
	}
	return movedLiteralsRefusal(ctx, kept, parentTenant)
}

// settleHookLiterals is the same for a hook. A fork's overlay replaces the
// body whole, so a stored header reaches another url only through the mask.
func settleHookLiterals(ctx context.Context, def *hooks.Def, parent hooks.Def, parentTenant string) error {
	kept, err := settleMaskedValues("body.headers", def.Body.Headers, parent.Body.Headers)
	if err != nil {
		return err
	}
	if def.Body.URL == parent.Body.URL {
		return nil
	}
	return movedLiteralsRefusal(ctx, kept, parentTenant)
}

// movedLiteralsRefusal refuses a version that would send the parent's literals
// (kept) to another destination, unless the caller is an operator of the
// tenant the parent is in; the shared tier's are the deployment operator's.
func movedLiteralsRefusal(ctx context.Context, kept []string, parentTenant string) error {
	if len(kept) == 0 || callerHasOperatorAuthority(ctx) ||
		(tools.IsOperatorPlane(ctx) && parentTenant == tools.RunIdentity(ctx).TenantID) {
		return nil
	}
	return fmt.Errorf("the stored literal value of %s is sent only to the url or command it was stored for, and only an operator may move it. "+
		"Send your own values, or a \"$cred:<name>\" reference, or an empty map to send none", strings.Join(kept, ", "))
}
