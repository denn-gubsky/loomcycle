package hookresult

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// marshalled renders msg as the channel message would carry it.
func marshalled(t *testing.T, msg map[string]any) map[string]any {
	t.Helper()
	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return out
}

func TestAdd_JSONOutputIsParsed(t *testing.T) {
	msg := map[string]any{}
	Add(msg, "\n  {\"departures\":[{\"id\":\"LH1\"}],\"count\":1}\n")
	got := marshalled(t, msg)
	res, ok := got["result"].(map[string]any)
	if !ok {
		t.Fatalf("result = %#v, want an object", got["result"])
	}
	if res["count"] != float64(1) {
		t.Errorf("result.count = %v, want 1", res["count"])
	}
	if _, cut := got["result_truncated"]; cut {
		t.Errorf("result_truncated set on a short output")
	}
}

func TestAdd_JSONArrayAndScalarAreParsed(t *testing.T) {
	for text, want := range map[string]any{`[1,2]`: []any{float64(1), float64(2)}, `42`: float64(42), `"quoted"`: "quoted"} {
		msg := map[string]any{}
		Add(msg, text)
		got := marshalled(t, msg)["result"]
		gb, _ := json.Marshal(got)
		wb, _ := json.Marshal(want)
		if string(gb) != string(wb) {
			t.Errorf("%s: result = %s, want %s", text, gb, wb)
		}
	}
}

func TestAdd_TextOutputIsAString(t *testing.T) {
	msg := map[string]any{}
	text := "Here are today's departures: {\"id\":\"LH1\"}"
	Add(msg, text)
	got := marshalled(t, msg)
	if got["result"] != text {
		t.Errorf("result = %#v, want the text verbatim", got["result"])
	}
}

func TestAdd_EmptyOutputIsNull(t *testing.T) {
	msg := map[string]any{}
	Add(msg, "")
	got := marshalled(t, msg)
	v, present := got["result"]
	if !present || v != nil {
		t.Errorf("result = %#v (present %v), want null", v, present)
	}
}

func TestAdd_OversizeOutputIsCutAtARuneBoundary(t *testing.T) {
	// A JSON document past the cap: cut, sent as text, and flagged. The
	// 3-byte rune straddles the cap so a byte cut would split it.
	text := `{"a":"` + strings.Repeat("x", MaxBytes-7) + "€€€" + `"}`
	msg := map[string]any{}
	Add(msg, text)
	got := marshalled(t, msg)
	s, ok := got["result"].(string)
	if !ok {
		t.Fatalf("result = %T, want a string", got["result"])
	}
	if len(s) > MaxBytes {
		t.Errorf("len(result) = %d, want at most %d", len(s), MaxBytes)
	}
	if !utf8.ValidString(s) {
		t.Errorf("the cut split a rune")
	}
	if !strings.HasPrefix(text, s) || len(s) < MaxBytes-3 {
		t.Errorf("the cut is not the text's longest valid prefix (len %d)", len(s))
	}
	if got["result_truncated"] != true {
		t.Errorf("result_truncated = %v, want true", got["result_truncated"])
	}
}

func TestAdd_OutputAtTheCapIsKept(t *testing.T) {
	text := strings.Repeat("y", MaxBytes)
	msg := map[string]any{}
	Add(msg, text)
	got := marshalled(t, msg)
	if got["result"] != text {
		t.Errorf("an output of exactly MaxBytes was altered")
	}
	if _, cut := got["result_truncated"]; cut {
		t.Errorf("result_truncated set at the cap")
	}
}

type oneRun store.Run

func (r oneRun) GetRun(context.Context, string) (store.Run, error) { return store.Run(r), nil }

// Only a completed run's answer is handed on. A rejected run's row keeps
// the answer its reviewer refused, and a failed or cancelled run's row keeps
// partial text: publishing either would pass on what the runtime withholds
// everywhere else.
func TestFinalText_OnlyACompletedRunsAnswerIsRead(t *testing.T) {
	result := []byte(`{"final_text":"the answer"}`)
	for _, st := range store.RunStatuses {
		text, err := FinalText(context.Background(), oneRun{ID: "r", Status: st, Result: result}, "r")
		want := ""
		if st == store.RunCompleted {
			want = "the answer"
		}
		if err != nil || text != want {
			t.Errorf("%s: FinalText = %q, %v, want %q", st, text, err, want)
		}
	}
}
