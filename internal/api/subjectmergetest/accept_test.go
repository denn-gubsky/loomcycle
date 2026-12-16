package subjectmergetest

// Accepting a change or retire proposal (RFC GQ P4.2; its transports in P7.5): POST
// /v1/_ontology/proposals with action accept, the AcceptOntologyChange RPC and the MCP
// ontology tool's op accept, over one real server.

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// acceptOutcome is one transport's answer to an accept: the result on success, else
// the refusal's code and the fingerprint its 409 carries.
type acceptOutcome struct {
	outcome
	res         connector.AcceptOntologyChangeResult
	fingerprint string
}

func (e *env) acceptHTTP(bearer, chunkID, fp string) acceptOutcome {
	req := map[string]any{"chunk_id": chunkID, "action": "accept", "plan_fingerprint": fp}
	if e.acceptMargins != nil {
		req["margins"] = e.acceptMargins
	}
	body, _ := json.Marshal(req)
	resp, raw := e.do(http.MethodPost, "/v1/_ontology/proposals", bearer, string(body), nil)
	o := acceptOutcome{outcome: outcome{ok: resp.StatusCode == http.StatusOK, raw: string(raw)}}
	if o.ok {
		// The route answers the ontology's state; the accept's own fields are two of them.
		_ = json.Unmarshal(raw, &o.res)
		return o
	}
	var b struct {
		Code        string `json:"code"`
		Fingerprint string `json:"fingerprint"`
	}
	_ = json.Unmarshal(raw, &b)
	o.code, o.fingerprint = b.Code, b.Fingerprint
	if resp.StatusCode == http.StatusForbidden && strings.Contains(string(raw), "insufficient") {
		o.code = "insufficient_scope"
	}
	return o
}

func (e *env) acceptGRPC(bearer, chunkID, fp string) acceptOutcome {
	ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+bearer)
	resp, err := e.grpc.AcceptOntologyChange(ctx, &loomcyclepb.AcceptOntologyChangeRequest{ChunkId: chunkID, PlanFingerprint: fp,
		Margins: e.acceptMargins})
	if err != nil {
		o := acceptOutcome{outcome: grpcOutcome(err)}
		for _, d := range status.Convert(err).Details() {
			if info, ok := d.(*errdetails.ErrorInfo); ok {
				o.fingerprint = info.GetMetadata()["fingerprint"]
			}
		}
		return o
	}
	res := connector.AcceptOntologyChangeResult{Tenant: resp.GetTenant()}
	if c := resp.GetChangeAccepted(); c != nil {
		rep := connector.OntologyChangeAcceptReport{Proposal: c.GetProposal(), Target: c.GetTarget(), TargetName: c.GetTargetName(),
			Kind: c.GetKind(), Op: c.GetOp(), Applied: c.GetApplied(), Risk: c.GetRisk(), Complete: c.GetComplete(),
			Superseded: c.GetSuperseded(), Warnings: c.GetWarnings(), Job: jobFromProto(c.GetJob())}
		for k, n := range c.GetCounts() {
			if rep.Counts == nil {
				rep.Counts = map[string]int{}
			}
			rep.Counts[k] = int(n)
		}
		res.ChangeAccepted = &rep
	}
	if s := resp.GetSchemeAccepted(); s != nil {
		res.SchemeAccepted = &connector.OntologySchemeAcceptReport{Scheme: s.GetScheme(), Concepts: int(s.GetConcepts()),
			SectionCreated: s.GetSectionCreated(), Warnings: s.GetWarnings(), Job: s.GetJob()}
	}
	return acceptOutcome{outcome: outcome{ok: true, raw: resp.String()}, res: res}
}

func (e *env) acceptMCP(bearer, chunkID, fp string) acceptOutcome {
	args := map[string]any{"op": "accept", "chunk_id": chunkID, "plan_fingerprint": fp}
	if e.acceptMargins != nil {
		args["margins"] = e.acceptMargins
	}
	o := acceptOutcome{outcome: e.toolMCP(bearer, "ontology", args)}
	if o.ok {
		_ = json.Unmarshal([]byte(o.raw), &o.res)
		return o
	}
	var b struct {
		Fingerprint string `json:"fingerprint"`
	}
	_ = json.Unmarshal([]byte(o.raw), &b)
	o.fingerprint = b.Fingerprint
	return o
}

var acceptSurfaces = []struct {
	name   string
	accept func(e *env, bearer, chunkID, fp string) acceptOutcome
}{
	{"http", (*env).acceptHTTP},
	{"grpc", (*env).acceptGRPC},
	{"mcp", (*env).acceptMCP},
}

// proposeRetireOfCites files a retire proposal of the fixture's relation, which a
// statement rests on (so accepting it needs a plan), and returns its chunk id.
func (e *env) proposeRetireOfCites() string {
	e.t.Helper()
	out := e.docCall(`{"op":"propose_entity","scope":"tenant","change":"retire","entry":"cites","section":"relations"}`)
	id, _ := out["chunk_id"].(string)
	if id == "" {
		e.t.Fatalf("propose_entity answered no chunk_id: %v", out)
	}
	return id
}

// TestAcceptOntologyChange_SameAnswerOnEveryTransport: each transport, on its own
// server seeded alike, refuses accepting a retire something rests on without a plan
// (plan_required, carrying the current fingerprint, writing nothing); with the plan's
// fingerprint each retires the relation, and the reports are the same.
func TestAcceptOntologyChange_SameAnswerOnEveryTransport(t *testing.T) {
	var first *connector.OntologyChangeAcceptReport
	for _, s := range acceptSurfaces {
		e := newEnv(t)
		f := e.seedPlanOntology()
		proposal := e.proposeRetireOfCites()
		plan, po := e.planHTTP(operator, []connector.OntologyChange{{Op: "proposal", ID: proposal}})
		if !po.ok {
			t.Fatalf("%s: plan of the proposal refused: %s %s", s.name, po.code, po.raw)
		}
		if o := s.accept(e, operator, proposal, ""); o.ok || o.code != "plan_required" || o.fingerprint != plan.Fingerprint {
			t.Errorf("%s: no fingerprint: ok=%v code %q fingerprint %q (%.300s), want plan_required carrying %s",
				s.name, o.ok, o.code, o.fingerprint, o.raw, plan.Fingerprint)
		}
		if again, _ := e.planHTTP(operator, []connector.OntologyChange{{Op: "proposal", ID: proposal}}); again.Fingerprint != plan.Fingerprint {
			t.Fatalf("%s: a refused accept changed the ontology", s.name)
		}
		o := s.accept(e, operator, proposal, plan.Fingerprint)
		if !o.ok {
			t.Fatalf("%s: accept refused: %s %s", s.name, o.code, o.raw)
		}
		if o.res.ChangeAccepted == nil {
			t.Fatalf("%s: accept answered no change_accepted: %s", s.name, o.raw)
		}
		rep := *o.res.ChangeAccepted
		if o.res.Tenant != tenant || rep.Proposal != proposal || rep.Target != f.cites || !reflect.DeepEqual(rep.Applied, []string{"retire"}) {
			t.Errorf("%s: accept = %+v, want the retire of cites applied", s.name, o.res)
		}
		// Chunk ids differ from server to server; the rest of the report must not.
		rep.Proposal, rep.Target = "", ""
		if first == nil {
			first = &rep
		} else if !reflect.DeepEqual(rep, *first) {
			a, _ := json.Marshal(rep)
			b, _ := json.Marshal(*first)
			t.Errorf("%s report = %s\nhttp = %s", s.name, a, b)
		}
	}
}

// TestAcceptOntologyChange_SameRefusalOnEveryTransport: a member and an isolated user
// of the tenant are turned away at each transport's scope gate and write nothing, and
// a chunk that is no proposal of the tenant's ontology is not_a_proposal on all three.
func TestAcceptOntologyChange_SameRefusalOnEveryTransport(t *testing.T) {
	e := newEnv(t)
	e.seedPlanOntology()
	proposal := e.proposeRetireOfCites()
	plan, _ := e.planHTTP(operator, []connector.OntologyChange{{Op: "proposal", ID: proposal}})
	for _, s := range acceptSurfaces {
		for _, who := range []struct{ name, bearer string }{{"a member", member}, {"an isolated user", isolated}} {
			if o := s.accept(e, who.bearer, proposal, plan.Fingerprint); o.ok || o.code != "insufficient_scope" {
				t.Errorf("%s: %s's accept: ok=%v code %q (%.200s), want refused at the scope gate", s.name, who.name, o.ok, o.code, o.raw)
			}
		}
		if o := s.accept(e, operator, e.dupRoot, ""); o.ok || o.code != "not_a_proposal" {
			t.Errorf("%s: a chunk that is no proposal: ok=%v code %q (%.200s), want not_a_proposal", s.name, o.ok, o.code, o.raw)
		}
	}
	if again, _ := e.planHTTP(operator, []connector.OntologyChange{{Op: "proposal", ID: proposal}}); again.Fingerprint != plan.Fingerprint {
		t.Errorf("a refused accept changed the ontology (fingerprint %s → %s)", plan.Fingerprint, again.Fingerprint)
	}
}
