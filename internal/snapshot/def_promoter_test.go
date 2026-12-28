package snapshot

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TestRoundTrip_DefPromoterKeepsEachStateAcrossCaptureAndRestore (RFC HP §2):
// the promoter on every guarded family's active pointer survives a capture and
// a restore in each of its three states. A restore that dropped a recorded
// promoter would hand the name to "unknown"; one that turned unknown into a
// recorded nobody would open the name to any member (D1).
func TestRoundTrip_DefPromoterKeepsEachStateAcrossCaptureAndRestore(t *testing.T) {
	ctx := context.Background()
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()

	member := &authz.SubjectRef{TenantID: "", Subject: "dev", TokenDefID: "def_dev", Class: "member"}
	states := map[string]store.DefPromoter{
		"recorded":   {Subject: member, Class: store.DefPromoterMember},
		"nobody":     {Class: store.DefPromoterNobody},
		"unrecorded": {},
	}

	type family struct {
		seed func(name string, p store.DefPromoter) error
		read func(s store.Store, name string) (*store.DefPromoter, error)
	}
	families := map[string]family{
		"agent": {
			seed: func(name string, p store.DefPromoter) error {
				r, err := src.AgentDefCreate(ctx, store.AgentDefRow{DefID: "adf_" + name, Name: name, Definition: json.RawMessage(`{"model":"x"}`)})
				if err != nil {
					return err
				}
				return src.AgentDefSetActive(ctx, "", name, r.DefID, "a_test", p)
			},
			read: func(s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.AgentDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
		},
		"skill": {
			seed: func(name string, p store.DefPromoter) error {
				r, err := src.SkillDefCreate(ctx, store.SkillDefRow{DefID: "sdf_" + name, Name: name, Definition: json.RawMessage(`{"body":"b"}`)})
				if err != nil {
					return err
				}
				return src.SkillDefSetActive(ctx, "", name, r.DefID, "a_test", p)
			},
			read: func(s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.SkillDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
		},
		"hook": {
			seed: func(name string, p store.DefPromoter) error {
				r, err := src.HookDefCreate(ctx, store.HookDefRow{DefID: "hdf_" + name, Name: name, Definition: json.RawMessage(`{"event":"PreToolUse","body":{"code":"return {decision:'allow'}"}}`)})
				if err != nil {
					return err
				}
				return src.HookDefSetActive(ctx, "", name, r.DefID, "a_test", p)
			},
			read: func(s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.HookDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
		},
		"mcp_server": {
			seed: func(name string, p store.DefPromoter) error {
				r, err := src.MCPServerDefCreate(ctx, store.MCPServerDefRow{DefID: "mdf_" + name, Name: name, Definition: json.RawMessage(`{"transport":"http","url":"https://example.test/mcp"}`)})
				if err != nil {
					return err
				}
				return src.MCPServerDefSetActive(ctx, "", name, r.DefID, "a_test", p)
			},
			read: func(s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.MCPServerDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
		},
		"team": {
			seed: func(name string, p store.DefPromoter) error {
				r, err := src.TeamDefCreate(ctx, store.TeamDefRow{DefID: "tdf_" + name, Name: name, Definition: json.RawMessage(`{"entry":"a"}`)})
				if err != nil {
					return err
				}
				if !p.Recorded() {
					// Promoted before the class was recorded, as a restore
					// of an older pointer writes it.
					_, err = src.SnapshotRestoreTeamDefActive(ctx, store.TeamDefActiveEntry{Name: name, DefID: r.DefID, PromotedAt: time.Now(),
						Promoter: &store.TeamDefPromoter{ACLOwnerUnrecorded: true}})
					return err
				}
				return src.TeamDefSetActive(ctx, "", name, r.DefID, "a_test", store.TeamDefPromoter{ACLOwner: p.Subject, Class: p.Class})
			},
			read: func(s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.TeamDefGetActive(ctx, "", name)
				if err != nil || r.ActivePromoter == nil {
					return nil, err
				}
				h := r.ActivePromoter.Holder()
				return &h, nil
			},
		},
		"schedule": {
			seed: func(name string, p store.DefPromoter) error {
				r, err := src.ScheduleDefCreate(ctx, store.ScheduleDefRow{DefID: "chd_" + name, Name: name, Definition: json.RawMessage(`{"agent":"a","schedule":"0 9 * * *"}`)})
				if err != nil {
					return err
				}
				return src.ScheduleDefSetActive(ctx, "", name, r.DefID, "a_test", p)
			},
			read: func(s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.ScheduleDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
		},
		"webhook": {
			seed: func(name string, p store.DefPromoter) error {
				r, err := src.WebhookDefCreate(ctx, store.WebhookDefRow{DefID: "whd_" + name, Name: name, Definition: json.RawMessage(`{"enabled":true,"agent":"a","delivery":"spawn","auth":{"kind":"hmac","signing_secret_env":"LOOMCYCLE_WH_SECRET"}}`)})
				if err != nil {
					return err
				}
				return src.WebhookDefSetActive(ctx, "", name, r.DefID, "a_test", p)
			},
			read: func(s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.WebhookDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
		},
		"a2a_agent": {
			seed: func(name string, p store.DefPromoter) error {
				r, err := src.A2AAgentDefCreate(ctx, store.A2AAgentDefRow{DefID: "aad_" + name, Name: name, Definition: json.RawMessage(`{"url":"https://peer.example/a2a","binding":"jsonrpc"}`)})
				if err != nil {
					return err
				}
				return src.A2AAgentDefSetActive(ctx, "", name, r.DefID, "a_test", p)
			},
			read: func(s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.A2AAgentDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
		},
		"a2a_server_card": {
			seed: func(name string, p store.DefPromoter) error {
				r, err := src.A2AServerCardDefCreate(ctx, store.A2AServerCardDefRow{DefID: "acd_" + name, Name: name, Definition: json.RawMessage(`{"name":"card","exposed_agents":[{"agent_name":"a"}]}`)})
				if err != nil {
					return err
				}
				return src.A2AServerCardDefSetActive(ctx, "", name, r.DefID, "a_test", p)
			},
			read: func(s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.A2AServerCardDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
		},
		"memory_backend": {
			seed: func(name string, p store.DefPromoter) error {
				r, err := src.MemoryBackendDefCreate(ctx, store.MemoryBackendDefRow{DefID: "mbd_" + name, Name: name, Definition: json.RawMessage(`{"kind":"inprocess"}`)})
				if err != nil {
					return err
				}
				return src.MemoryBackendDefSetActive(ctx, "", name, r.DefID, "a_test", p)
			},
			read: func(s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.MemoryBackendDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
		},
		"document_source": {
			seed: func(name string, p store.DefPromoter) error {
				r, err := src.DocumentSourceDefCreate(ctx, store.DocumentSourceDefRow{DefID: "dsd_" + name, Name: name, Definition: json.RawMessage(`{"kind":"remote","config":{"base_url":"https://example.test"}}`)})
				if err != nil {
					return err
				}
				return src.DocumentSourceDefSetActive(ctx, "", name, r.DefID, "a_test", p)
			},
			read: func(s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.DocumentSourceDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
		},
	}
	for fam, f := range families {
		for state, p := range states {
			if err := f.seed(fam+"-"+state, p); err != nil {
				t.Fatalf("seed %s %s: %v", fam, state, err)
			}
		}
	}

	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	if _, err := Restore(ctx, dst, raw, RestoreOptions{Validators: passValidators()}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	for fam, f := range families {
		for state, want := range states {
			got, err := f.read(dst, fam+"-"+state)
			if err != nil {
				t.Fatalf("%s %s: read restored pointer: %v", fam, state, err)
			}
			if got == nil || got.Class != want.Class || (got.Subject == nil) != (want.Subject == nil) ||
				(want.Subject != nil && !reflect.DeepEqual(*got.Subject, *want.Subject)) {
				t.Errorf("%s %s: restored promoter %+v, want %+v", fam, state, got, want)
			}
		}
	}
}

// An entry from a snapshot taken before the promoter was recorded has no
// promoter field. It restores a pointer whose holder is unknown, never one a
// nobody holds.
func TestRestore_AnActiveEntryFromAnOlderSnapshotHasAnUnrecordedPromoter(t *testing.T) {
	var old AgentDefActiveEntry
	if err := json.Unmarshal([]byte(`{"name":"a","def_id":"d","promoted_at":"2026-01-01T00:00:00Z"}`), &old); err != nil {
		t.Fatal(err)
	}
	if got := defPromoterRow(old.Promoter); got.Recorded() || got.Subject != nil {
		t.Errorf("an older snapshot's pointer restores with promoter %+v, want unrecorded", got)
	}
	var team TeamDefPromoterEntry
	if err := json.Unmarshal([]byte(`{"operator_key_restricted":false,"isolated":false,"acl_owner_recorded":true}`), &team); err != nil {
		t.Fatal(err)
	}
	if got := promoterRow(&team).Holder(); got.Recorded() {
		t.Errorf("an older snapshot's team pointer restores with holder %+v, want unrecorded", got)
	}
}
