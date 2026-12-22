package appgrant

import "testing"

// TestCheck_MediaToNeedsFileKeep — `to` writes into a volume as File op=keep
// does, so a program needs that name too: neither Media alone nor another
// File op will do.
func TestCheck_MediaToNeedsFileKeep(t *testing.T) {
	const plain = `{"op":"generate","makes":"picture","prompt":"x"}`
	const copying = `{"op":"generate","makes":"picture","prompt":"x","to":{"volume":{"name":"docs","path":"a/"}}}`
	const chunk = `{"op":"generate","makes":"picture","prompt":"x","to":{"document":{"scope":"user","chunk_id":"c"}}}`
	for _, tc := range []struct {
		name, input string
		file        []string
		ok          bool
	}{
		{"a chunk with File keep", chunk, []string{"keep"}, false},
		{"no copy", plain, nil, true},
		{"null to", `{"op":"generate","makes":"picture","prompt":"x","to":null}`, nil, true},
		{"copy without File", copying, nil, false},
		{"copy with File stat", copying, []string{"stat"}, false},
		{"copy with File keep", copying, []string{"keep"}, true},
	} {
		g := Grant{Tools: map[string][]string{"Media": {"generate"}, "File": tc.file}, ModelBudget: true}
		if d := Check(g, "Media", []byte(tc.input)); (d.Refusal == nil) != tc.ok {
			t.Errorf("%s: refusal = %v, want allowed %v", tc.name, d.Refusal, tc.ok)
		}
	}
	const moving = `{"op":"animate","svg":"<svg/>","to":{"volume":{"name":"docs","path":"a/"}}}`
	for _, file := range []string{"stat", "keep"} {
		g := Grant{Tools: map[string][]string{"Media": {"animate"}, "File": {file}}}
		if d := Check(g, "Media", []byte(moving)); (d.Refusal == nil) != (file == "keep") {
			t.Errorf("animate with File %s: %v", file, d.Refusal)
		}
	}
	g := Grant{Tools: map[string][]string{"Media": {"generate"}, "Document": {"set_asset"}}, ModelBudget: true}
	if d := Check(g, "Media", []byte(chunk)); d.Refusal != nil {
		t.Errorf("a chunk with Document set_asset: %v", d.Refusal)
	}
}
