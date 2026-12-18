package http

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// An access-control refusal met by a workspace program's call is recorded
// with transport app; one met by the run's own call carries none.
func TestACLRecord_AProgramsRefusalCarriesTransportApp(t *testing.T) {
	sink := &recordingAudit{}
	s := &Server{tokenAudit: sink}
	surface := authz.Surface{Action: "write", Type: "document", Name: "d"}
	run := tools.WithRunID(context.Background(), "run_p")
	s.recordToolACLEvent(tools.WithAppCall(run, &tools.AppCall{Tool: "Document"}), "acl_denied", surface, authz.Decision{})
	s.recordACLEvent(run, auth.Principal{}, "acl_denied", surface, authz.Decision{})
	evs := sink.events()
	if len(evs) != 2 || evs[0].Transport != "app" || evs[1].Transport != "" {
		t.Errorf("records = %+v, want the program's with transport app and the run's without", evs)
	}
}
