package grpc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

type walkStepsMock struct {
	mockConnector
	saw []any
	out connector.WalkSteps
	err error
}

func (m *walkStepsMock) ListWalkSteps(_ context.Context, walkID string, limit int, cursor string) (connector.WalkSteps, error) {
	m.saw = []any{walkID, limit, cursor}
	return m.out, m.err
}

// requireSet fails on a field of v, at any depth, that holds its zero value.
func requireSet(t *testing.T, path string, v reflect.Value) {
	t.Helper()
	if v.IsZero() {
		t.Fatalf("%s is not set: the comparison would pass without it", path)
	}
	switch {
	case v.Type() == reflect.TypeFor[time.Time]():
	case v.Kind() == reflect.Struct:
		for i := range v.NumField() {
			requireSet(t, path+"."+v.Type().Field(i).Name, v.Field(i))
		}
	case v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Struct:
		requireSet(t, path+"[0]", v.Index(0))
	}
}

// The answer holds every field of the HTTP one: a field added to the
// connector's shape and not to the proto message fails here.
func TestGrpcListWalkSteps_CarriesEveryFieldOfTheHTTPAnswer(t *testing.T) {
	at := time.Date(2027, 1, 2, 3, 4, 5, 6000, time.UTC)
	mock := &walkStepsMock{out: connector.WalkSteps{WalkID: "r_w", Status: "completed", Terminal: "done", Recorded: "partial",
		NextCursor: "step_9", Content: "withheld", ByWithheld: true,
		Steps: []connector.WalkStep{{
			TeamStepInfo: providers.TeamStepInfo{State: "review", Visit: 2, Handler: "agent", Agent: "reviewer", Outcome: "done", Edge: "success",
				Next: "done", Limit: "state", CancelledRun: "r_c", Error: "e", StartedAt: at, EndedAt: at},
			EndedAt: "2027-01-02T03:05:00Z", Decision: json.RawMessage(`{"q":"yes"}`), MembersTruncated: true,
			Members: []connector.WalkStepMember{{RunID: "r_m", Agent: "reviewer", Status: "completed", Answer: "ok", AnswerTruncated: true,
				Verdicts: []connector.WalkStepVerdict{{Verdict: "sent_back", Round: 1, At: "t", By: "maria", ByTenant: "platform", Feedback: "again", FeedbackTruncated: true}}}},
		}}}}
	requireSet(t, "WalkSteps", reflect.ValueOf(mock.out))
	client, cleanup := startTestServerWithConnector(t, mock)
	defer cleanup()
	resp, err := client.ListWalkSteps(context.Background(), &loomcyclepb.ListWalkStepsRequest{WalkId: "r_w", Limit: 7, Cursor: "step_4"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []any{"r_w", 7, "step_4"}; !reflect.DeepEqual(mock.saw, want) {
		t.Errorf("the connector saw %v, want %v", mock.saw, want)
	}

	asMap := func(b []byte, err error) map[string]any {
		t.Helper()
		var m map[string]any
		if err == nil {
			err = json.Unmarshal(b, &m)
		}
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	want := asMap(json.Marshal(mock.out))
	got := asMap(protojson.MarshalOptions{UseProtoNames: true}.Marshal(resp))
	// The proto message keeps the record apart, and the decision as bytes.
	step := got["steps"].([]any)[0].(map[string]any)
	for k, v := range step["step"].(map[string]any) {
		step[k] = v
	}
	delete(step, "step")
	raw, err := base64.StdEncoding.DecodeString(step["decision"].(string))
	step["decision"] = asMap(raw, err)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("gRPC answers\n%v\nwant HTTP's\n%v", got, want)
	}
}

func TestGrpcListWalkSteps_MapsEachRefusal(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want codes.Code
	}{
		{fmt.Errorf("%w: limit", connector.ErrInvalidWalkSteps), codes.InvalidArgument},
		{&store.ErrNotFound{Kind: "run", ID: "r_w"}, codes.NotFound},
		{connector.ErrAuditUnavailable, codes.Unavailable},
		{errors.New("disk"), codes.Internal},
	} {
		client, cleanup := startTestServerWithConnector(t, &walkStepsMock{err: tc.err})
		if _, err := client.ListWalkSteps(context.Background(), &loomcyclepb.ListWalkStepsRequest{WalkId: "r_w"}); status.Code(err) != tc.want {
			t.Errorf("%v is answered %v, want %v", tc.err, err, tc.want)
		}
		cleanup()
	}
}
