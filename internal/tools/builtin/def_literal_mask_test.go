package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// literalDefFamily is one of the two families whose definition may hold a
// literal header, driven through its own tool.
type literalDefFamily struct {
	name string
	base context.Context
	exec func(context.Context, string) (map[string]any, string, bool)
	// overlay is a definition with these headers (a JSON object) sent to host.
	overlay func(host, headers string) string
	// headers digs the headers out of a definition.
	headers func(def map[string]any) map[string]any
	stored  func(id string) (body, sha string)
}

const (
	literalHostA = "https://n8n.example.com/x"
	literalHostB = "https://internal.example/x"
)

func literalDefFamilies(t *testing.T) []literalDefFamily {
	t.Helper()
	run := execOn(t)
	mcpTool, mcpCtx, done := mcpServerDefFixture(t)
	t.Cleanup(done)
	hookTool, _ := hookDefFixture(t)
	object := func(v any) map[string]any {
		m, _ := v.(map[string]any)
		return m
	}
	return []literalDefFamily{
		{
			name: "mcpserver", base: mcpCtx, exec: run(mcpTool),
			overlay: func(host, headers string) string {
				return `{"transport":"http","url":"` + host + `","headers":` + headers + `}`
			},
			headers: func(def map[string]any) map[string]any { return object(def["headers"]) },
			stored: func(id string) (string, string) {
				r, err := mcpTool.Store.MCPServerDefGet(context.Background(), id)
				if err != nil {
					t.Fatal(err)
				}
				return string(r.Definition), r.ContentSHA256
			},
		},
		{
			name: "hook", base: hookTenantCtx("acme"), exec: run(hookTool),
			overlay: func(host, headers string) string {
				return `{"event":"pre","body":{"kind":"http","url":"` + host + `","headers":` + headers + `}}`
			},
			headers: func(def map[string]any) map[string]any { return object(object(def["body"])["headers"]) },
			stored: func(id string) (string, string) {
				r, err := hookTool.Store.HookDefGet(context.Background(), id)
				if err != nil {
					t.Fatal(err)
				}
				return string(r.Definition), r.ContentSHA256
			},
		},
	}
}

func (f literalDefFamily) must(t *testing.T, ctx context.Context, in string) (map[string]any, string) {
	t.Helper()
	out, text, refused := f.exec(ctx, in)
	if refused {
		t.Fatalf("%s: %s", in, text)
	}
	return out, text
}

func literalCallers(base context.Context) (admin, ops, dev context.Context) {
	return signIn(base, tools.TierOperatorPlane, "root", []string{auth.ScopeAdmin}),
		signIn(base, tools.TierOperatorPlane, "ops", []string{auth.ScopeTenant}),
		signIn(base, tools.TierMember, "dev", []string{auth.ScopeRunsCreate})
}

// A literal header is answered to nobody, its author and an admin included, in
// any version and by any op; the reference beside it is. What is stored, and
// its hash, stay the author's.
func TestLiteralDef_HeadersAreMaskedOnEveryReadAndStoredAsWritten(t *testing.T) {
	const refs = `"X-Env":"Bearer ${LOOMCYCLE_PEER}","X-Run":"${run.credentials.my-peer}"`
	for _, f := range literalDefFamilies(t) {
		t.Run(f.name, func(t *testing.T) {
			admin, ops, dev := literalCallers(f.base)
			check := func(who, text string) {
				t.Helper()
				if strings.Contains(text, "dummy-") {
					t.Errorf("%s reads a literal: %s", who, text)
				}
				if !strings.Contains(text, literalCredentialMask) || !strings.Contains(text, `Bearer ${LOOMCYCLE_PEER}`) || !strings.Contains(text, `${run.credentials.my-peer}`) {
					t.Errorf("%s does not read the mask and the references: %s", who, text)
				}
			}
			v1, text := f.must(t, admin, `{"op":"create","name":"peer","overlay":`+f.overlay(literalHostA, `{"Authorization":"Bearer dummy-one",`+refs+`}`)+`}`)
			check("the author's create", text)
			v2, text := f.must(t, admin, `{"op":"fork","name":"peer","promote":true,"overlay":`+f.overlay(literalHostA, `{"Authorization":"Bearer dummy-two",`+refs+`}`)+`}`)
			check("the author's fork", text)

			for who, ctx := range map[string]context.Context{"admin": admin, "operator": ops, "member": dev} {
				for _, v := range []map[string]any{v1, v2} {
					_, text = f.must(t, ctx, `{"op":"get","def_id":"`+v["def_id"].(string)+`"}`)
					check(who+"'s get", text)
				}
				list, text := f.must(t, ctx, `{"op":"list","name":"peer"}`)
				check(who+"'s list", text)
				if n := len(list["versions"].([]any)); n != 2 {
					t.Errorf("%s lists %d versions, want 2", who, n)
				}
			}
			for v, want := range map[*map[string]any]string{&v1: "dummy-one", &v2: "dummy-two"} {
				body, sha := f.stored((*v)["def_id"].(string))
				if !strings.Contains(body, "Bearer "+want) {
					t.Errorf("the stored value changed: %s", body)
				}
				if sha == "" || (*v)["content_sha256"] != sha {
					t.Errorf("content_sha256 = %v, stored %q", (*v)["content_sha256"], sha)
				}
			}
		})
	}
}

// An edit that sends an answer back keeps the stored value under it. The mask
// is never stored: where it stands for nothing, the write is refused.
func TestLiteralDef_TheMaskSentBackKeepsTheStoredValue(t *testing.T) {
	for _, f := range literalDefFamilies(t) {
		t.Run(f.name, func(t *testing.T) {
			_, ops, _ := literalCallers(f.base)
			f.must(t, ops, `{"op":"create","name":"peer","overlay":`+f.overlay(literalHostA, `{"Authorization":"Bearer dummy-one","X-Ref":"${run.user_bearer}"}`)+`}`)
			list, _ := f.must(t, ops, `{"op":"list","name":"peer"}`)
			headers := f.headers(list["versions"].([]any)[0].(map[string]any)["definition"].(map[string]any))
			headers["X-New"] = "dummy-new"
			sent, err := json.Marshal(headers)
			if err != nil {
				t.Fatal(err)
			}
			fork := func(headers string) string {
				return `{"op":"fork","name":"peer","overlay":` + f.overlay(literalHostA, headers) + `}`
			}
			out, _ := f.must(t, ops, fork(string(sent)))
			body, _ := f.stored(out["def_id"].(string))
			if !strings.Contains(body, "Bearer dummy-one") || !strings.Contains(body, "dummy-new") || strings.Contains(body, literalCredentialMask) {
				t.Errorf("the round trip stored %s", body)
			}

			for what, in := range map[string]string{
				"under a new name":    fork(`{"X-Other":"` + literalCredentialMask + `"}`),
				"over a reference":    fork(`{"X-Ref":"` + literalCredentialMask + `"}`),
				"inside a value":      fork(`{"Authorization":"Bearer ` + literalCredentialMask + `"}`),
				"in a new definition": `{"op":"create","name":"fresh","overlay":` + f.overlay(literalHostA, `{"Authorization":"`+literalCredentialMask+`"}`) + `}`,
			} {
				if out, text, refused := f.exec(ops, in); !refused {
					t.Errorf("the mask %s was accepted: %v", what, out)
				} else if strings.Contains(text, "dummy-") {
					t.Errorf("the refusal quotes a literal: %s", text)
				}
			}
		})
	}
}

// Masking a value would hide nothing from a member who can fork the
// definition to a url of its own and have the value sent there.
func TestLiteralDef_AMemberCannotAimAnotherAuthorsLiteralAtANewURL(t *testing.T) {
	for _, f := range literalDefFamilies(t) {
		t.Run(f.name, func(t *testing.T) {
			_, ops, dev := literalCallers(f.base)
			f.must(t, ops, `{"op":"create","name":"peer","overlay":`+f.overlay(literalHostA, `{"Authorization":"Bearer dummy-one"}`)+`}`)
			fork := func(overlay string) string { return `{"op":"fork","name":"peer","overlay":` + overlay + `}` }
			masked := `{"Authorization":"` + literalCredentialMask + `"}`

			refusals := []string{fork(f.overlay(literalHostB, masked))}
			if f.name == "mcpserver" { // a hook's fork replaces the body whole
				refusals = append(refusals, fork(`{"url":"`+literalHostB+`"}`))
			}
			for _, in := range refusals {
				if out, text, refused := f.exec(dev, in); !refused {
					t.Errorf("%s was accepted: %v", in, out)
				} else if strings.Contains(text, "dummy-") {
					t.Errorf("the refusal quotes the literal: %s", text)
				}
			}

			f.must(t, dev, fork(f.overlay(literalHostA, masked)))
			f.must(t, dev, fork(`{"description":"the same connection"}`))
			f.must(t, dev, fork(f.overlay(literalHostB, `{"Authorization":"Bearer dummy-mine"}`)))
			f.must(t, dev, fork(f.overlay(literalHostB, `{}`)))
			out, _ := f.must(t, ops, fork(f.overlay(literalHostB, masked)))
			if body, _ := f.stored(out["def_id"].(string)); !strings.Contains(body, "dummy-one") {
				t.Errorf("the operator's move lost the value: %s", body)
			}
		})
	}
}

// A stdio server's env values are held to the same rule as headers.
func TestMCPServerDef_EnvLiteralsAreMaskedAndKept(t *testing.T) {
	tool, done := mcpEnvRuleFixture(t)
	defer done()
	admin := mcpAdminCtx("acme")
	exec := execOn(t)(tool)
	out, text, refused := exec(admin, `{"op":"create","name":"local","overlay":{"transport":"stdio","command":"peer","env":{"PEER_KEY":"dummy-env","PEER_REF":"${LOOMCYCLE_PEER}"}}}`)
	if refused {
		t.Fatal(text)
	}
	_, text, _ = exec(mcpTenantOperatorCtx("acme"), `{"op":"get","def_id":"`+out["def_id"].(string)+`"}`)
	if strings.Contains(text, "dummy-env") || !strings.Contains(text, literalCredentialMask) || !strings.Contains(text, "${LOOMCYCLE_PEER}") {
		t.Errorf("get: %s", text)
	}
	if _, text, refused = exec(admin, `{"op":"fork","name":"local","promote":true,"overlay":{"env":{"PEER_KEY":"`+literalCredentialMask+`"}}}`); refused {
		t.Fatal(text)
	}
	if got := storedOverlay(t, tool, "acme", "local").Env["PEER_KEY"]; got != "dummy-env" {
		t.Errorf("env after the round trip = %q", got)
	}
}

func TestIsLiteralDefValue_AReferenceInARunDefaultIsNotALiteral(t *testing.T) {
	for v, want := range map[string]bool{
		"":                                    false,
		"Bearer $cred:peer":                   false,
		"${LOOMCYCLE_X}":                      false,
		"${run.user_bearer}":                  false,
		"Bearer ${run.credentials.my-peer}":   false,
		"Bearer ${run.credentials.p:-${X_Y}}": false,
		"${run.credentials.p:-Bearer ${X_Y}}": false,
		"${run.credentials.p:-$cred:peer}":    false,
		"${run.credentials.p:-dummy}":         true,
		"${run.credentials.p:-dummy${X_Y}}":   true,
		"${X_Y:-dummy}":                       true,
		"${X_Y} dummy":                        true,
		"Bearer dummy":                        true,
		"application/json":                    true,
	} {
		if got := isLiteralDefValue(v); got != want {
			t.Errorf("isLiteralDefValue(%q) = %v, want %v", v, got, want)
		}
	}
}

// A body whose maps cannot be read is answered as null, never as it is; the
// field names are matched in any case, as the decoder does.
func TestReadableDefinition_AnUnreadableBodyIsNotAnswered(t *testing.T) {
	for _, body := range []string{`{"headers":["dummy"]}`, `{"env":{"a":{"b":"dummy"}}}`, `"dummy"`, `{`} {
		if out := readableMCPServerDefinition(json.RawMessage(body)); out != nil {
			t.Errorf("%s was answered as %s", body, out)
		}
	}
	if out := readableHookDefinition(json.RawMessage(`{"body":{"headers":["dummy"]}}`)); out != nil {
		t.Errorf("answered as %s", out)
	}
	if out := string(readableMCPServerDefinition(json.RawMessage(`{"Headers":{"a":"dummy"},"ENV":{"b":"dummy"}}`))); strings.Contains(out, "dummy") || !strings.Contains(out, literalCredentialMask) {
		t.Errorf("another spelling of the keys kept its literal: %s", out)
	}
}

// A tenant operator may fork a shared MCP server as it is, and the copy is its
// tenant's; the literal in it is still the deployment operator's, so no number
// of forks lets the tenant send it elsewhere. A value of the tenant's own is
// the tenant's to move.
func TestMCPServerDef_ASharedLiteralIsNotMovedThroughATenantsOwnFork(t *testing.T) {
	tool, _, done := mcpServerDefFixture(t)
	defer done()
	exec := execOn(t)(tool)
	ops := mcpTenantOperatorCtx("acme")
	must := func(ctx context.Context, in string) string {
		t.Helper()
		out, text, refused := exec(ctx, in)
		if refused {
			t.Fatalf("%s: %s", in, text)
		}
		return out["def_id"].(string)
	}
	moves := map[string]string{
		"url alone": `{"url":"` + literalHostB + `"}`,
		"mask":      `{"url":"` + literalHostB + `","headers":{"X-Mine":"` + literalCredentialMask + `","Authorization":"` + literalCredentialMask + `"}}`,
	}
	must(mcpOpenModeOperatorCtx(), `{"op":"create","name":"peer","overlay":{"transport":"http","url":"`+literalHostA+`","headers":{"Authorization":"Bearer dummy-shared"}}}`)
	copied := must(ops, `{"op":"fork","name":"peer","overlay":{"description":"ours"}}`)
	added := must(ops, forkInput("peer", copied, `{"headers":{"Authorization":"`+literalCredentialMask+`","X-Mine":"dummy-mine"}}`))
	for what, overlay := range moves {
		if _, text, refused := exec(ops, forkInput("peer", added, overlay)); !refused || !strings.Contains(text, "only an operator may move it") {
			t.Errorf("%s: the shared literal was moved (refused=%v): %s", what, refused, text)
		}
	}
	if _, text, refused := exec(ops, forkInput("peer", copied, moves["url alone"])); !refused {
		t.Errorf("the first copy was moved: %s", text)
	}

	replaced := must(ops, forkInput("peer", added, `{"headers":{"Authorization":"Bearer dummy-own"}}`))
	must(ops, forkInput("peer", replaced, moves["url alone"]))
	must(mcpAdminCtx("acme"), forkInput("peer", added, moves["url alone"]))
}

// A hook has no such path: a shared one is not forked into a tenant at all.
func TestHookDef_ASharedHooksLiteralIsNotCopiedIntoATenant(t *testing.T) {
	tool, _ := hookDefFixture(t)
	exec := execOn(t)(tool)
	out, text, refused := exec(mcpOpenModeOperatorCtx(), `{"op":"create","name":"gate","overlay":{"event":"pre","body":{"kind":"http","url":"`+literalHostA+`","headers":{"Authorization":"Bearer dummy-shared"}}}}`)
	if refused {
		t.Fatal(text)
	}
	for _, ctx := range []context.Context{mcpTenantOperatorCtx("acme"), mcpAdminCtx("acme")} {
		if _, text, refused = exec(ctx, forkInput("gate", out["def_id"].(string), `{"description":"ours"}`)); !refused {
			t.Errorf("a shared hook was forked into a tenant: %s", text)
		}
	}
}
