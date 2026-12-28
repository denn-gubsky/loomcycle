package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// What a caller reads of a stored webhook or schedule, and what a fork takes
// over from one (review finding B-2). Three rules:
//
//   - A literal user_credentials value is never answered, to anyone: the key
//     stays and the value is literalCredentialMask.
//   - The body is answered only to an operator and to whoever it is the
//     business of (triggerDefReader.readable). Everyone else in the tenant
//     learns that the definition exists, whether it is active, and the class
//     of its holder.
//   - A fork carries a literal over only for the caller who wrote it, or an
//     operator of the tenant that owns it (inheritsLiterals). Reading and
//     using are the same thing here: whoever forks picks the agent the
//     credential is handed to.

// literalCredentialMask stands for a literal user_credentials value in every
// answer. A fork that sends it back keeps the stored value; it is refused as
// a value of its own, so it is never stored. The spaces and brackets keep it
// from being anybody's real token.
const literalCredentialMask = "[literal value hidden by loomcycle]"

// triggerDefReadDescription is what both tools' descriptions say of the rules.
const triggerDefReadDescription = `A literal user_credentials value is never answered: it reads "` + literalCredentialMask + `" and its key is in ` +
	`masked_credentials ($cred: references and env names stay readable). Send the mask back in a fork to keep the stored value; anywhere else it is refused. ` +
	`A fork or hook edit carries over a literal only from a version you wrote (an operator: from any version of its own tenant); otherwise the new version is ` +
	`capture_disabled until those keys are supplied, as after a snapshot restore. ` +
	`A member reads the definition of a name it holds or a version it wrote; any other row comes back with redacted: true, ` +
	`no definition, its holder's class (holder) and whether it is the active version (active).`

const userCredentialsKey = "user_credentials"

// credentialReferenceRe matches the forms that name a secret without holding
// one. A ${NAME:-default} is not among them: the default is text.
var credentialReferenceRe = regexp.MustCompile(`\$(?:cred|ghapp|oauth):[A-Za-z0-9_-]{1,128}|\$\{[A-Za-z0-9_.]+\}`)

// isLiteralCredential reports whether a user_credentials value holds a secret
// itself: anything but references and an auth-scheme word before one.
func isLiteralCredential(v string) bool {
	if strings.TrimSpace(v) == "" {
		return false
	}
	if !credentialReferenceRe.MatchString(v) {
		return true
	}
	for _, w := range strings.Fields(credentialReferenceRe.ReplaceAllString(v, " ")) {
		switch strings.ToLower(w) {
		case "bearer", "basic", "token":
		default:
			return true
		}
	}
	return false
}

// eachLiteralCredential rewrites the literal user_credentials values of a
// stored body with edit and returns the keys it touched, sorted. ok is false
// for a body that cannot be read that far, which a caller must not pass on: a
// secret in it cannot be told from the rest. A body with no literal comes back
// byte for byte.
func eachLiteralCredential(body json.RawMessage, edit func(creds map[string]string, key string)) (out json.RawMessage, keys []string, ok bool) {
	if len(body) == 0 {
		return body, nil, true
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil {
		return nil, nil, false
	}
	for field, raw := range top {
		// The decoder that fires the definition ignores case, so this does.
		if !strings.EqualFold(field, userCredentialsKey) {
			continue
		}
		var creds map[string]string
		if json.Unmarshal(raw, &creds) != nil {
			return nil, nil, false
		}
		touched := false
		for _, k := range sortedKeysOf(creds) {
			if isLiteralCredential(creds[k]) {
				edit(creds, k)
				keys = append(keys, k)
				touched = true
			}
		}
		if !touched {
			continue
		}
		enc, err := json.Marshal(creds)
		if err != nil {
			return nil, nil, false
		}
		top[field] = enc
	}
	if len(keys) == 0 {
		return body, nil, true
	}
	enc, err := json.Marshal(top)
	if err != nil {
		return nil, nil, false
	}
	sort.Strings(keys)
	return enc, slices.Compact(keys), true
}

func sortedKeysOf(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// settleMaskedCredentials takes literalCredentialMask out of an overlay's
// user_credentials: over a literal the parent holds (base, already without
// the ones this caller may not carry over) the stored value stands; anywhere
// else there is nothing it could mean, and storing it would send it as a
// credential.
func settleMaskedCredentials(base, overlay map[string]string) error {
	for _, k := range sortedKeysOf(overlay) {
		v := overlay[k]
		if !strings.Contains(v, literalCredentialMask) {
			continue
		}
		if v != literalCredentialMask || !isLiteralCredential(base[k]) {
			return fmt.Errorf("user_credentials.%s is the mask an answer shows in place of a stored value, and there is no stored value of yours to keep for it: send the credential itself, or a \"$cred:<name>\" reference", k)
		}
		delete(overlay, k)
	}
	return nil
}

// triggerDefRow is the part of a webhook or schedule row the rules read.
type triggerDefRow struct {
	DefID, Name, TenantID, ParentDefID string
	Definition                         json.RawMessage
	BootstrappedFromStatic             bool
}

// author is whom the row's body records as its writer (server-stamped at
// create, fork and hook edit); nil when none was recorded.
func (r triggerDefRow) author() *authz.SubjectRef {
	var def struct {
		ACLOwner *authz.SubjectRef `json:"acl_owner"`
	}
	if json.Unmarshal(r.Definition, &def) != nil {
		return nil
	}
	return def.ACLOwner
}

// triggerDefReader answers one call's rows. It remembers what it looked up,
// so a listing reads each name's holder once.
type triggerDefReader struct {
	ctx    context.Context
	st     store.Store
	fam    defFamily
	static func(string) bool
	get    func(defID string) (triggerDefRow, error)

	caller   *authz.SubjectRef
	holders  map[[2]string]nameHolder
	readings map[string]bool
}

func newTriggerDefReader(ctx context.Context, st store.Store, fam defFamily, static func(string) bool, get func(string) (triggerDefRow, error)) *triggerDefReader {
	return &triggerDefReader{ctx: ctx, st: st, fam: fam, static: static, get: get,
		caller: tools.AuthorACLOwner(ctx), holders: map[[2]string]nameHolder{}, readings: map[string]bool{}}
}

func (v *triggerDefReader) holder(tenantID, name string) nameHolder {
	k := [2]string{tenantID, name}
	h, ok := v.holders[k]
	if !ok {
		var err error
		if h, err = nameHolderOf(v.ctx, v.st, v.fam, v.static, tenantID, name); err != nil {
			h = holderUnknown // a check that did not run shows nothing
		}
		v.holders[k] = h
	}
	return h
}

// seesEveryBody reports a caller the body rule does not narrow: an operator's
// own call; a run an operator started; and a run with nobody behind it (open
// mode, a yaml trigger), in which there is no member to hide a body from.
func (v *triggerDefReader) seesEveryBody() bool {
	if tools.IsOperatorPlane(v.ctx) {
		return true
	}
	if tools.IsOffRunPlane(v.ctx) {
		return false
	}
	return v.caller == nil || aclres.IsOperatorClass(v.caller.Class)
}

// readable reports whether the caller may read r's body: it holds the name
// (so it can judge what others propose for it), or it wrote r. A fork takes
// over its parent's fields, so a version the caller wrote is readable only
// when what it was forked from is: a proposal is not a way to read the
// original.
func (v *triggerDefReader) readable(r triggerDefRow) bool {
	if v.seesEveryBody() {
		return true
	}
	if v.holder(r.TenantID, r.Name) == holderCaller {
		return true
	}
	var chain []string
	answer := false
	for {
		if known, ok := v.readings[r.DefID]; ok {
			answer = known
			break
		}
		if slices.Contains(chain, r.DefID) {
			break // a lineage that loops proves nothing
		}
		chain = append(chain, r.DefID)
		if !sameSubject(r.author(), v.caller) {
			break
		}
		if r.ParentDefID == "" {
			answer = true
			break
		}
		parent, err := v.get(r.ParentDefID)
		if err != nil {
			break
		}
		r = parent
	}
	for _, id := range chain {
		v.readings[id] = answer
	}
	return answer
}

func sameSubject(a, b *authz.SubjectRef) bool {
	return a != nil && b != nil && a.TenantID == b.TenantID && a.Subject == b.Subject
}

// shape turns a row's full answer into the one this caller gets, and reports
// whether the body is in it. A field that goes is an optional one of the
// clients' row types.
func (v *triggerDefReader) shape(resp map[string]any, r triggerDefRow) bool {
	if v != nil {
		resp["definition"] = r.Definition
		return true
	}
	body, masked, ok := eachLiteralCredential(r.Definition, func(creds map[string]string, k string) {
		creds[k] = literalCredentialMask
	})
	if v.readable(r) && ok {
		resp["definition"] = body
		if len(masked) > 0 {
			resp["masked_credentials"] = masked
		}
		return true
	}
	delete(resp, "definition")
	resp["description"] = ""
	resp["redacted"] = true
	resp["holder"] = v.holder(r.TenantID, r.Name).class()
	activeID, found, err := activeDefID(v.ctx, v.st, v.fam, r.TenantID, r.Name)
	resp["active"] = err == nil && found && activeID == r.DefID
	return false
}

// class is the holder's class as a redacted row names it, never the subject.
func (h nameHolder) class() string {
	switch h {
	case holderNobody:
		return "nobody"
	case holderCaller, holderMember, holderAMember:
		return "member"
	case holderOperator:
		return "operator"
	case holderRun:
		return "run"
	}
	return "unknown"
}

// inheritsLiterals reports whether a fork by this caller carries the literal
// credentials of r over. Holding the name is not enough: a member may take a
// name nobody holds, or accept a colleague's proposal, and neither makes the
// colleague's token theirs to hand to an agent they pick.
func (v *triggerDefReader) inheritsLiterals(r triggerDefRow) bool {
	if v != nil {
		return true
	}
	ownTenant := r.TenantID == tools.RunIdentity(v.ctx).TenantID
	if tools.IsOperatorPlane(v.ctx) {
		// The shared tier's values are the deployment operator's, not a
		// tenant operator's.
		return ownTenant || callerHasOperatorAuthority(v.ctx)
	}
	author := r.author()
	if sameSubject(author, v.caller) {
		return true
	}
	if author != nil || v.caller != nil || tools.IsOffRunPlane(v.ctx) || r.BootstrappedFromStatic || !ownTenant {
		return false
	}
	// Nobody on either side: a run with no caller over a version with no
	// recorded writer. Only under a name such a run put in force, so not a
	// version written before writers were recorded.
	p, found, err := activeDefPromoter(v.ctx, v.st, v.fam, r.TenantID, r.Name)
	return err == nil && found && p.Class == store.DefPromoterRun && p.Subject == nil
}

// inheritedBody is the parent body a new version starts from, and the keys of
// the literal credentials that did not come with it.
func (v *triggerDefReader) inheritedBody(r triggerDefRow) (json.RawMessage, []string, error) {
	if v.inheritsLiterals(r) {
		return r.Definition, nil, nil
	}
	body, dropped, ok := eachLiteralCredential(r.Definition, func(creds map[string]string, k string) { delete(creds, k) })
	if !ok {
		return nil, nil, fmt.Errorf("the parent definition could not be read")
	}
	return body, dropped, nil
}

// withDropped adds the credential keys a new version did not take over to its
// capture_disabled list: like one restored from a snapshot, it does not fire
// until they are supplied, rather than firing without them.
func withDropped(listed, dropped []string) []string {
	out := slices.Clone(listed)
	for _, k := range dropped {
		if !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}
