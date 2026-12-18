package builtin

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// TestInputKeys_PresenceAgreesWithTheDecoder: for every key spelling, a field
// counts as present exactly when encoding/json fills the struct field from it —
// case variants, and the non-ASCII runes Unicode folds onto ASCII letters (the
// Kelvin sign onto k, the long s onto s), included.
func TestInputKeys_PresenceAgreesWithTheDecoder(t *testing.T) {
	kelvin, longS := string(rune(0x212A)), string(rune(0x017F))
	type target struct {
		Fields string `json:"fields"`
		Key    string `json:"key"`
		Status string `json:"status"`
		Merge  string `json:"merge_into"`
	}
	for _, k := range []string{
		"fields", "Fields", "FIELDS", "fIeLdS", "field", "fields_", "fieldsx",
		"key", "KEY", kelvin + "ey", kelvin + "EY",
		"status", "STATUS", longS + "tatus", longS + "TATUS",
		"merge_into", "MERGE_INTO", "Merge_Into", "mergeinto", "merge-into",
	} {
		raw, _ := json.Marshal(map[string]string{k: "v"})
		var got target
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		present := inputKeys(raw)
		for name, filled := range map[string]bool{
			"fields": got.Fields != "", "key": got.Key != "", "status": got.Status != "", "merge_into": got.Merge != "",
		} {
			if _, has := present[name]; has != filled {
				t.Errorf("key %q: present[%q] = %v, but the decoder filled the field: %v", k, name, has, filled)
			}
		}
	}
	if inputKeys(json.RawMessage(`not json`)) != nil || inputKeys(json.RawMessage(`null`)) != nil {
		t.Errorf("inputKeys of a non-object should be nil")
	}
}

// TestDocument_UpdateChunk_CaseVariantKeysAreWritten: update_chunk decodes a key
// whatever its case, so it must also WRITE it. Before the fix the write read
// presence case-exactly: "Title"/"Fields"/"Status"/"Tags"/"BODY" were decoded,
// answered success, bumped the revision — and changed nothing.
func TestDocument_UpdateChunk_CaseVariantKeysAreWritten(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	cid, _, rev := seedChunk(t, d, ctx, "old")
	call := fmt.Sprintf(`{"op":"update_chunk","scope":"agent","id":%q,"revision":%d,`+
		`"Title":"New title","STATUS":"published","Fields":{"a":1},"Tags":["x"],"BODY":"new body"}`, cid, rev)
	if _, res := docExec(t, d, ctx, call); res.IsError {
		t.Fatalf("update_chunk: %s", res.Text)
	}
	out, res := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"agent","id":%q}`, cid))
	if res.IsError {
		t.Fatalf("get_chunk: %s", res.Text)
	}
	if out["title"] != "New title" || out["status"] != "published" || out["body"] != "new body" {
		t.Errorf("chunk = title %v, status %v, body %v; want the case-variant keys written", out["title"], out["status"], out["body"])
	}
	if f, _ := out["fields"].(map[string]any); f["a"] != float64(1) {
		t.Errorf("fields = %v, want {a:1}", out["fields"])
	}
	if !strings.Contains(fmt.Sprint(out["tags"]), "x") {
		t.Errorf("tags = %v, want [x]", out["tags"])
	}
}

// TestClusterEdit_CaseVariantFieldsUpdateIsRefused: the draft-cluster guard reads
// whether update_chunk carries fields; "FIELDS" is fields to the decoder, so it
// must be to the guard too.
func TestClusterEdit_CaseVariantFieldsUpdateIsRefused(t *testing.T) {
	d, k, cl := newPlainDraft(t)
	op := k.f.operator
	c, _ := chunkOf(t, d, op, cl[0])
	f, _ := c["fields"].(map[string]any)
	moved := map[string]any{}
	for k, v := range f {
		moved[k] = v
	}
	moved["level"] = 2
	mb, _ := json.Marshal(moved)
	if _, res := docExec(t, d, op, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":%q,"revision":%v,"FIELDS":%s}`, cl[0], c["revision"], mb)); !res.IsError || !strings.Contains(res.Text, "use_cluster_edit") {
		t.Errorf("update_chunk with FIELDS changing level = %s, want use_cluster_edit", res.Text)
	}
}

// TestEffectiveClassInputs_CaseVariantKeysAreTheUpdatedValues: the class rules
// judge the type, title and fields a chunk will have AFTER update_chunk; a
// case-variant key is part of that update.
func TestEffectiveClassInputs_CaseVariantKeysAreTheUpdatedValues(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	cid, _, rev := seedChunk(t, d, ctx, "old")
	raw := json.RawMessage(fmt.Sprintf(`{"op":"update_chunk","scope":"agent","id":%q,"revision":%d,"Type":"memo","TITLE":"T2","Fields":{"a":1}}`, cid, rev))
	var in docInput
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatal(err)
	}
	key, mscope, err := d.resolveScope(ctx, "agent")
	if err != nil {
		t.Fatal(err)
	}
	typ, fields, title, _, _, ok := d.effectiveClassInputs(ctx, key, mscope, &in, raw)
	if !ok || typ != "memo" || title != "T2" || fields["a"] != float64(1) {
		t.Errorf("effective inputs = type %q, title %q, fields %v (ok %v); want memo, T2, {a:1}", typ, title, fields, ok)
	}
}

// TestOverlayClearsUserBearer_CaseVariantKey: the overlay decoder reads
// "User_Bearer" as user_bearer, so an empty one clears the bearer too; and with
// two spellings of the key, the decoded value — not whichever spelling a map
// iteration lands on — decides.
func TestOverlayClearsUserBearer_CaseVariantKey(t *testing.T) {
	decoded := func(ov string) string {
		var d mergedScheduleDef
		if err := json.Unmarshal([]byte(ov), &d); err != nil {
			t.Fatal(err)
		}
		return d.UserBearer
	}
	for _, ov := range []string{`{"User_Bearer":""}`, `{"USER_BEARER":null}`} {
		if !overlayClearsUserBearer(json.RawMessage(ov), decoded(ov)) {
			t.Errorf("overlayClearsUserBearer(%s) = false, want true", ov)
		}
	}
	for _, ov := range []string{`{"User_Bearer":"$cred:x"}`, `{"User_Bearer":"","user_bearer":"$cred:x"}`} {
		// Many tries: which spelling a map keeps follows Go's random map order.
		for i := 0; i < 200; i++ {
			if overlayClearsUserBearer(json.RawMessage(ov), decoded(ov)) {
				t.Fatalf("overlayClearsUserBearer(%s) = true on try %d; the decoder keeps a set bearer", ov, i)
			}
		}
	}
}

// TestScheduleDefTool_ACaseVariantEmptyBearerForkRemovesIt: through a real fork,
// "User_Bearer":"" removes the parent's bearer, as user_bearer:"" does.
func TestScheduleDefTool_ACaseVariantEmptyBearerForkRemovesIt(t *testing.T) {
	tool, ctx := scheduleBearerFixture(t)
	putCredential(t, tool.Credentials, "acme", "tenant", "", "tok", nil)
	if text, isErr := scheduleCreate(t, tool, ctx, "s", `{"agent":"digest","schedule":"0 6 * * *","user_id":"alice","user_bearer":"$cred:tok"}`); isErr {
		t.Fatal(text)
	}
	res, err := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"s","overlay":{"User_Bearer":""}}`))
	if err != nil || res.IsError {
		t.Fatalf("fork: %v %s", err, res.Text)
	}
	if got := activeScheduleDef(t, tool, "s").UserBearer; got != "" {
		t.Errorf("a fork with User_Bearer \"\": %q, want it removed", got)
	}
}

// TestDocument_UpsertChunk_CaseVariantTagsReplaceTags: upsert_chunk onto an
// existing chunk replace-sets its tags when tags is sent, in any case.
func TestDocument_UpsertChunk_CaseVariantTagsReplaceTags(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"D"}`)
	doc, root := out["document_id"].(string), out["root_chunk_id"].(string)
	out, r := docExec(t, d, ctx, `{"op":"upsert_chunk","scope":"user","document_id":"`+doc+`","parent_id":"`+root+`","natural_key":"ent:x","title":"X","tags":["t1"]}`)
	if r.IsError {
		t.Fatalf("upsert create: %s", r.Text)
	}
	c := out["id"].(string)
	if _, r := docExec(t, d, ctx, `{"op":"upsert_chunk","scope":"user","document_id":"`+doc+`","natural_key":"ent:x","title":"X","Tags":[]}`); r.IsError {
		t.Fatalf("upsert update: %s", r.Text)
	}
	if got := chunkTags(t, d, ctx, c); len(got) != 0 {
		t.Errorf("tags after Tags:[] = %v, want none", got)
	}
}
