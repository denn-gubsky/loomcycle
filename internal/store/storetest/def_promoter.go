package storetest

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RunDefPromoter runs the RFC HP promoter-record contract against a store. It
// is its own runner, not a row of Run, beside RunEgressRouteDefs: Run's table
// is held to its length by the function-length ratchet.
func RunDefPromoter(t *testing.T, factory Factory) {
	t.Helper()
	t.Run("DefActivePointerRecordsItsPromoter", func(t *testing.T) {
		s, cleanup := factory(t)
		defer cleanup()
		testDefActivePointerRecordsItsPromoter(t, s)
	})
	t.Run("AgentDefSetActiveRetireOthersRecordsItsPromoter", func(t *testing.T) {
		s, cleanup := factory(t)
		defer cleanup()
		testAgentDefSetActiveRetireOthersRecordsItsPromoter(t, s)
	})
}

// testAgentDefSetActiveRetireOthersRecordsItsPromoter: a promote that also
// retires the other versions (RFC HO D6) is a promote, so it records who
// made the pointer active exactly as AgentDefSetActive does (RFC HP §2).
func testAgentDefSetActiveRetireOthersRecordsItsPromoter(t *testing.T, s store.Store) {
	ctx := context.Background()
	const name = "promo-rto"
	a, err := s.AgentDefCreate(ctx, mkDef("promo-rto-a", name, ""))
	if err != nil {
		t.Fatalf("create a: %v", err)
	}
	b, err := s.AgentDefCreate(ctx, mkDef("promo-rto-b", name, ""))
	if err != nil {
		t.Fatalf("create b: %v", err)
	}
	if err := s.AgentDefSetActive(ctx, "", name, a.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatalf("set active a: %v", err)
	}
	member := &authz.SubjectRef{TenantID: "", Subject: "dev", TokenDefID: "def_dev", Class: "member"}
	want := store.DefPromoter{Subject: member, Class: store.DefPromoterMember}
	if _, err := s.AgentDefSetActiveRetireOthers(ctx, "", name, b.DefID, "a_test", want, false); err != nil {
		t.Fatalf("set active retire others: %v", err)
	}
	got, err := s.AgentDefGetActive(ctx, "", name)
	if err != nil {
		t.Fatalf("get active: %v", err)
	}
	if got.ActivePromoter == nil || got.ActivePromoter.Class != want.Class ||
		got.ActivePromoter.Subject == nil || got.ActivePromoter.Subject.Subject != member.Subject {
		t.Fatalf("promoter after retire-others = %+v, want %+v", got.ActivePromoter, want)
	}
}

// promoterFamily is one definition family's active-pointer surface, so the
// RFC HP promoter record is checked alike on every family that carries it.
type promoterFamily struct {
	name      string
	create    func(ctx context.Context, s store.Store, id, name string) (string, error)
	setActive func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error
	getActive func(ctx context.Context, s store.Store, name string) (*store.DefPromoter, error)
	snapshot  func(ctx context.Context, s store.Store, name string) (store.DefPromoter, bool, error)
	restore   func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error
}

func promoterFamilies() []promoterFamily {
	return []promoterFamily{
		{
			name: "agent",
			create: func(ctx context.Context, s store.Store, id, name string) (string, error) {
				r, err := s.AgentDefCreate(ctx, mkDef(id, name, ""))
				return r.DefID, err
			},
			setActive: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				return s.AgentDefSetActive(ctx, "", name, defID, "a_test", p)
			},
			getActive: func(ctx context.Context, s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.AgentDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
			snapshot: func(ctx context.Context, s store.Store, name string) (store.DefPromoter, bool, error) {
				es, err := s.SnapshotReadAgentDefActive(ctx)
				for _, e := range es {
					if e.Name == name {
						return e.Promoter, true, err
					}
				}
				return store.DefPromoter{}, false, err
			},
			restore: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				_, err := s.SnapshotRestoreAgentDefActive(ctx, store.AgentDefActiveEntry{Name: name, DefID: defID, PromotedAt: time.Now(), Promoter: p})
				return err
			},
		},
		{
			name: "skill",
			create: func(ctx context.Context, s store.Store, id, name string) (string, error) {
				r, err := s.SkillDefCreate(ctx, mkSkillDef(id, name, ""))
				return r.DefID, err
			},
			setActive: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				return s.SkillDefSetActive(ctx, "", name, defID, "a_test", p)
			},
			getActive: func(ctx context.Context, s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.SkillDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
			snapshot: func(ctx context.Context, s store.Store, name string) (store.DefPromoter, bool, error) {
				es, err := s.SnapshotReadSkillDefActive(ctx)
				for _, e := range es {
					if e.Name == name {
						return e.Promoter, true, err
					}
				}
				return store.DefPromoter{}, false, err
			},
			restore: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				_, err := s.SnapshotRestoreSkillDefActive(ctx, store.SkillDefActiveEntry{Name: name, DefID: defID, PromotedAt: time.Now(), Promoter: p})
				return err
			},
		},
		{
			name: "hook",
			create: func(ctx context.Context, s store.Store, id, name string) (string, error) {
				r, err := s.HookDefCreate(ctx, mkHookDef(id, "", name, ""))
				return r.DefID, err
			},
			setActive: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				return s.HookDefSetActive(ctx, "", name, defID, "a_test", p)
			},
			getActive: func(ctx context.Context, s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.HookDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
			snapshot: func(ctx context.Context, s store.Store, name string) (store.DefPromoter, bool, error) {
				es, err := s.SnapshotReadHookDefActive(ctx)
				for _, e := range es {
					if e.Name == name {
						return e.Promoter, true, err
					}
				}
				return store.DefPromoter{}, false, err
			},
			restore: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				_, err := s.SnapshotRestoreHookDefActive(ctx, store.HookDefActiveEntry{Name: name, DefID: defID, PromotedAt: time.Now(), Promoter: p})
				return err
			},
		},
		{
			name: "mcp_server",
			create: func(ctx context.Context, s store.Store, id, name string) (string, error) {
				r, err := s.MCPServerDefCreate(ctx, mkMCPServerDef(id, name, ""))
				return r.DefID, err
			},
			setActive: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				return s.MCPServerDefSetActive(ctx, "", name, defID, "a_test", p)
			},
			getActive: func(ctx context.Context, s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.MCPServerDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
			snapshot: func(ctx context.Context, s store.Store, name string) (store.DefPromoter, bool, error) {
				es, err := s.SnapshotReadMCPServerDefActive(ctx)
				for _, e := range es {
					if e.Name == name {
						return e.Promoter, true, err
					}
				}
				return store.DefPromoter{}, false, err
			},
			restore: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				_, err := s.SnapshotRestoreMCPServerDefActive(ctx, store.MCPServerDefActiveEntry{Name: name, DefID: defID, PromotedAt: time.Now(), Promoter: p})
				return err
			},
		},
		{
			// The team pointer keeps its subject in promoter_acl_owner and
			// records only the class beside it; Holder reads the three states.
			name: "team",
			create: func(ctx context.Context, s store.Store, id, name string) (string, error) {
				r, err := s.TeamDefCreate(ctx, mkTeamDef(id, name, ""))
				return r.DefID, err
			},
			setActive: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				return s.TeamDefSetActive(ctx, "", name, defID, "a_test", store.TeamDefPromoter{ACLOwner: p.Subject, Class: p.Class})
			},
			getActive: func(ctx context.Context, s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.TeamDefGetActive(ctx, "", name)
				if err != nil || r.ActivePromoter == nil {
					return nil, err
				}
				h := r.ActivePromoter.Holder()
				return &h, nil
			},
			snapshot: func(ctx context.Context, s store.Store, name string) (store.DefPromoter, bool, error) {
				es, err := s.SnapshotReadTeamDefActive(ctx)
				for _, e := range es {
					if e.Name == name {
						return e.Promoter.Holder(), true, err
					}
				}
				return store.DefPromoter{}, false, err
			},
			restore: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				tp := &store.TeamDefPromoter{ACLOwner: p.Subject, Class: p.Class, ACLOwnerUnrecorded: !p.Recorded()}
				_, err := s.SnapshotRestoreTeamDefActive(ctx, store.TeamDefActiveEntry{Name: name, DefID: defID, PromotedAt: time.Now(), Promoter: tp})
				return err
			},
		},
	}
}

// triggerPromoterFamilies are the families whose pointers gained the promoter
// record later (migration 0193): a schedule, a webhook, the A2A two, a memory
// backend and a document source.
func triggerPromoterFamilies() []promoterFamily {
	return []promoterFamily{
		{
			name: "schedule",
			create: func(ctx context.Context, s store.Store, id, name string) (string, error) {
				r, err := s.ScheduleDefCreate(ctx, store.ScheduleDefRow{DefID: id, Name: name, Definition: json.RawMessage(`{"agent":"a","schedule":"0 9 * * *"}`)})
				return r.DefID, err
			},
			setActive: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				return s.ScheduleDefSetActive(ctx, "", name, defID, "a_test", p)
			},
			getActive: func(ctx context.Context, s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.ScheduleDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
			snapshot: func(ctx context.Context, s store.Store, name string) (store.DefPromoter, bool, error) {
				es, err := s.SnapshotReadScheduleDefActive(ctx)
				for _, e := range es {
					if e.Name == name {
						return e.Promoter, true, err
					}
				}
				return store.DefPromoter{}, false, err
			},
			restore: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				_, err := s.SnapshotRestoreScheduleDefActive(ctx, store.ScheduleDefActiveEntry{Name: name, DefID: defID, PromotedAt: time.Now(), Promoter: p})
				return err
			},
		},
		{
			name: "webhook",
			create: func(ctx context.Context, s store.Store, id, name string) (string, error) {
				r, err := s.WebhookDefCreate(ctx, store.WebhookDefRow{DefID: id, Name: name, Definition: json.RawMessage(`{"enabled":true,"agent":"a","delivery":"spawn","auth":{"kind":"hmac","signing_secret_env":"LOOMCYCLE_WH_SECRET"}}`)})
				return r.DefID, err
			},
			setActive: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				return s.WebhookDefSetActive(ctx, "", name, defID, "a_test", p)
			},
			getActive: func(ctx context.Context, s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.WebhookDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
			snapshot: func(ctx context.Context, s store.Store, name string) (store.DefPromoter, bool, error) {
				es, err := s.SnapshotReadWebhookDefActive(ctx)
				for _, e := range es {
					if e.Name == name {
						return e.Promoter, true, err
					}
				}
				return store.DefPromoter{}, false, err
			},
			restore: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				_, err := s.SnapshotRestoreWebhookDefActive(ctx, store.WebhookDefActiveEntry{Name: name, DefID: defID, PromotedAt: time.Now(), Promoter: p})
				return err
			},
		},
		{
			name: "a2a_agent",
			create: func(ctx context.Context, s store.Store, id, name string) (string, error) {
				r, err := s.A2AAgentDefCreate(ctx, store.A2AAgentDefRow{DefID: id, Name: name, Definition: json.RawMessage(`{"url":"https://peer.example/a2a","binding":"jsonrpc"}`)})
				return r.DefID, err
			},
			setActive: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				return s.A2AAgentDefSetActive(ctx, "", name, defID, "a_test", p)
			},
			getActive: func(ctx context.Context, s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.A2AAgentDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
			snapshot: func(ctx context.Context, s store.Store, name string) (store.DefPromoter, bool, error) {
				es, err := s.SnapshotReadA2AAgentDefActive(ctx)
				for _, e := range es {
					if e.Name == name {
						return e.Promoter, true, err
					}
				}
				return store.DefPromoter{}, false, err
			},
			restore: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				_, err := s.SnapshotRestoreA2AAgentDefActive(ctx, store.A2AAgentDefActiveEntry{Name: name, DefID: defID, PromotedAt: time.Now(), Promoter: p})
				return err
			},
		},
		{
			name: "a2a_server_card",
			create: func(ctx context.Context, s store.Store, id, name string) (string, error) {
				r, err := s.A2AServerCardDefCreate(ctx, store.A2AServerCardDefRow{DefID: id, Name: name, Definition: json.RawMessage(`{"name":"card","exposed_agents":[{"agent_name":"a"}]}`)})
				return r.DefID, err
			},
			setActive: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				return s.A2AServerCardDefSetActive(ctx, "", name, defID, "a_test", p)
			},
			getActive: func(ctx context.Context, s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.A2AServerCardDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
			snapshot: func(ctx context.Context, s store.Store, name string) (store.DefPromoter, bool, error) {
				es, err := s.SnapshotReadA2AServerCardDefActive(ctx)
				for _, e := range es {
					if e.Name == name {
						return e.Promoter, true, err
					}
				}
				return store.DefPromoter{}, false, err
			},
			restore: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				_, err := s.SnapshotRestoreA2AServerCardDefActive(ctx, store.A2AServerCardDefActiveEntry{Name: name, DefID: defID, PromotedAt: time.Now(), Promoter: p})
				return err
			},
		},
		{
			name: "memory_backend",
			create: func(ctx context.Context, s store.Store, id, name string) (string, error) {
				r, err := s.MemoryBackendDefCreate(ctx, store.MemoryBackendDefRow{DefID: id, Name: name, Definition: json.RawMessage(`{"kind":"inprocess"}`)})
				return r.DefID, err
			},
			setActive: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				return s.MemoryBackendDefSetActive(ctx, "", name, defID, "a_test", p)
			},
			getActive: func(ctx context.Context, s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.MemoryBackendDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
			snapshot: func(ctx context.Context, s store.Store, name string) (store.DefPromoter, bool, error) {
				es, err := s.SnapshotReadMemoryBackendDefActive(ctx)
				for _, e := range es {
					if e.Name == name {
						return e.Promoter, true, err
					}
				}
				return store.DefPromoter{}, false, err
			},
			restore: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				_, err := s.SnapshotRestoreMemoryBackendDefActive(ctx, store.MemoryBackendDefActiveEntry{Name: name, DefID: defID, PromotedAt: time.Now(), Promoter: p})
				return err
			},
		},
		{
			name: "document_source",
			create: func(ctx context.Context, s store.Store, id, name string) (string, error) {
				r, err := s.DocumentSourceDefCreate(ctx, store.DocumentSourceDefRow{DefID: id, Name: name, Definition: json.RawMessage(`{"kind":"remote","config":{"base_url":"https://example.test"}}`)})
				return r.DefID, err
			},
			setActive: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				return s.DocumentSourceDefSetActive(ctx, "", name, defID, "a_test", p)
			},
			getActive: func(ctx context.Context, s store.Store, name string) (*store.DefPromoter, error) {
				r, err := s.DocumentSourceDefGetActive(ctx, "", name)
				return r.ActivePromoter, err
			},
			snapshot: func(ctx context.Context, s store.Store, name string) (store.DefPromoter, bool, error) {
				es, err := s.SnapshotReadDocumentSourceDefActive(ctx)
				for _, e := range es {
					if e.Name == name {
						return e.Promoter, true, err
					}
				}
				return store.DefPromoter{}, false, err
			},
			restore: func(ctx context.Context, s store.Store, name, defID string, p store.DefPromoter) error {
				_, err := s.SnapshotRestoreDocumentSourceDefActive(ctx, store.DocumentSourceDefActiveEntry{Name: name, DefID: defID, PromotedAt: time.Now(), Promoter: p})
				return err
			},
		},
	}
}

func samePromoterRecord(a, b store.DefPromoter) bool {
	return reflect.DeepEqual(a.Subject, b.Subject) && a.Class == b.Class
}

// testDefActivePointerRecordsItsPromoter (RFC HP §2): every family's active
// pointer records who promoted it in three states — recorded (a subject and
// its class), recorded as nobody (a class, no subject) and UNRECORDED (no
// class: a pointer from before the record) — on the active read the guard
// asks AND on the snapshot read. Unknown must never read back as nobody, nor
// nobody as unknown; each promote replaces the record; a restore keeps each
// state; and a class naming neither plane is refused, not stored.
func testDefActivePointerRecordsItsPromoter(t *testing.T, s store.Store) {
	ctx := context.Background()
	member := &authz.SubjectRef{TenantID: "", Subject: "dev", TokenDefID: "def_dev", Class: "member"}
	recorded := store.DefPromoter{Subject: member, Class: store.DefPromoterMember}
	nobody := store.DefPromoter{Class: store.DefPromoterNobody}
	unrecorded := store.DefPromoter{}

	for _, f := range append(promoterFamilies(), triggerPromoterFamilies()...) {
		t.Run(f.name, func(t *testing.T) {
			check := func(what, name string, want store.DefPromoter) {
				t.Helper()
				active, err := f.getActive(ctx, s, name)
				if err != nil {
					t.Fatalf("%s: get active: %v", what, err)
				}
				if active == nil {
					t.Fatalf("%s: the active read carries no promoter", what)
				}
				snap, ok, err := f.snapshot(ctx, s, name)
				if err != nil || !ok {
					t.Fatalf("%s: snapshot read: found=%v err=%v", what, ok, err)
				}
				for side, got := range map[string]store.DefPromoter{"active": *active, "snapshot": snap} {
					if !samePromoterRecord(got, want) || got.Recorded() != want.Recorded() {
						t.Errorf("%s (%s): got %+v subject %+v; want %+v subject %+v", what, side, got, got.Subject, want, want.Subject)
					}
				}
			}
			mk := func(suffix string) (string, string) {
				t.Helper()
				name := "hp-" + f.name + "-" + suffix
				id, err := f.create(ctx, s, "hp-"+f.name+"-"+suffix+"-1", name)
				if err != nil {
					t.Fatalf("create %s: %v", name, err)
				}
				return name, id
			}

			name, id := mk("live")
			if err := f.setActive(ctx, s, name, id, recorded); err != nil {
				t.Fatal(err)
			}
			check("a promote by a member", name, recorded)
			if err := f.setActive(ctx, s, name, id, nobody); err != nil {
				t.Fatal(err)
			}
			check("a re-promote with no subject", name, nobody)
			if err := f.setActive(ctx, s, name, id, recorded); err != nil {
				t.Fatal(err)
			}
			check("a re-promote by a member again", name, recorded)
			// A caller that names no class records nothing: the holder
			// reads back unknown, never as the previous one or as nobody.
			if err := f.setActive(ctx, s, name, id, unrecorded); err != nil {
				t.Fatal(err)
			}
			check("a promote that names no class", name, unrecorded)
			for _, bad := range []store.DefPromoter{
				{Subject: member, Class: "admin"},
				// "No principal" must never be stored as an operator's, nor
				// a subject's promote as nobody's.
				{Class: store.DefPromoterOperator},
				{Class: store.DefPromoterMember},
				{Subject: member, Class: store.DefPromoterNobody},
			} {
				if err := f.setActive(ctx, s, name, id, bad); err == nil {
					t.Errorf("a promote with class %q and subject %v was stored", bad.Class, bad.Subject)
				}
			}
			check("after the refused promotes", name, unrecorded)

			for state, p := range map[string]store.DefPromoter{"recorded": recorded, "nobody": nobody, "unrecorded": unrecorded} {
				rname, rid := mk("restored-" + state)
				if err := f.restore(ctx, s, rname, rid, p); err != nil {
					t.Fatalf("restore %s: %v", state, err)
				}
				check("a restored "+state+" pointer", rname, p)
			}
		})
	}
}
