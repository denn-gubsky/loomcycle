package fluid

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestHideSources_LeavesOnlyWhatWasRead(t *testing.T) {
	sha := strings.Repeat("a", 64)
	const doc = `"document":{"scope":"user","chunk_id":"SECRET"}`
	pic := `{"id":"p","type":"image","src":{` + doc + `,"media":"` + sha + `"},"poster":{"volume":{"name":"SECRET","path":"SECRET.png"},"media":"` + sha + `"}}`
	tree, err := ParseTree([]byte(`{"rev":1,"root":{"id":"r","type":"stack","children":[` + pic + `,
		{"id":"live","type":"image","src":{"file":"a.png"}},
		{"id":"x","type":"x-dial","src":{"own":1}},
		{"id":"t","type":"text","text":"words","src":{` + doc + `,"revision":2}},
		{"id":"v","type":"video","label":"v","sources":[{"src":{"inbox":"SECRET.mp4","media":"` + sha + `","duration_ms":900},"type":"video/mp4"}],"captions":[{"src":{"inbox":"SECRET.vtt","media":"` + sha + `"},"lang":"en"}]},
		{"id":"o","type":"table","columns":[{"key":"id"}],"from":{"rows":"/o"},"src":{"sql":{"scope":"user","query":"SELECT 'SECRET'"},"read_at":"2026-12-23T01:02:03Z"}},
		{"id":"b","type":"button","label":"b","on":{"press":{"event":"go","then":[
			{"op":"replace","id":"b","node":` + strings.Replace(pic, `"id":"p"`, `"id":"b"`, 1) + `},
			{"op":"update","id":"t","props":{"text":"w","src":{` + doc + `,"revision":2},"on":{"press":{"event":"go","then":[{"op":"update","id":"t","props":{"text":"y","src":{` + doc + `,"revision":2}}}]}}}}]}}}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := HideSources(tree); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(tree)
	got := string(b)
	if strings.Contains(got, "SECRET") || strings.Contains(got, "read_at") {
		t.Errorf("a source is left: %s", got)
	}
	for _, keep := range []string{`{"file":"a.png"}`, `{"own":1}`, `"text":"words"`, `"duration_ms":900`} {
		if !strings.Contains(got, keep) {
			t.Errorf("%s is gone: %s", keep, got)
		}
	}
	if n := strings.Count(got, sha); n != 6 {
		t.Errorf("%d hashes left, want 6: %s", n, got)
	}
}
