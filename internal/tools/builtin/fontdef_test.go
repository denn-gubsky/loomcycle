package builtin

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluid/shell"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HM Amendment 5 §A5.1: FontDef, a tenant's own WOFF2 fonts, written by
// its operators only.

func fontDefFixture(t *testing.T) *FontDef {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return &FontDef{Store: s}
}

// fontOperatorCtx is a tenant operator on an operator surface: no run on
// ctx, a substrate:tenant principal.
func fontOperatorCtx(tenant string) context.Context {
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_http-admin", TenantID: tenant})
	return auth.WithPrincipal(ctx, auth.Principal{TenantID: tenant, Subject: "op-" + tenant, Scopes: []string{auth.ScopeTenant}})
}

// bundledWOFF2 returns the bundled face whose file name starts with prefix:
// real OFL-1.1 WOFF2 files (licences in internal/fluid/shell/fonts).
func bundledWOFF2(t *testing.T, prefix string) []byte {
	t.Helper()
	for _, n := range shell.FontNames() {
		if strings.HasPrefix(n, prefix+".") {
			b, _, _ := shell.Font(n)
			return b
		}
	}
	t.Fatalf("no bundled %s face", prefix)
	return nil
}

func faceData(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func shaOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func runFont(t *testing.T, tool *FontDef, ctx context.Context, in map[string]any) (map[string]any, string, bool) {
	t.Helper()
	raw, _ := json.Marshal(in)
	res, err := tool.Execute(ctx, raw)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.IsError {
		return nil, res.Text, true
	}
	return decodeResult(t, res.Text), res.Text, false
}

func wantFontRefused(t *testing.T, tool *FontDef, ctx context.Context, in map[string]any, want string) {
	t.Helper()
	_, text, isErr := runFont(t, tool, ctx, in)
	if !isErr || !strings.Contains(text, want) {
		t.Errorf("%v\n got (error=%v): %s\nwant an error containing %q", in["op"], isErr, text, want)
	}
}

func TestFontDef_CreateStoresFacesByHashAndForkReusesThem(t *testing.T) {
	tool := fontDefFixture(t)
	ctx := fontOperatorCtx("acme")
	inter, nunito := bundledWOFF2(t, "inter"), bundledWOFF2(t, "nunito")
	out, text, isErr := runFont(t, tool, ctx, map[string]any{"op": "create", "name": "acme-sans", "family": "Acme Sans", "license": "OFL-1.1",
		"faces": []map[string]any{
			{"weight": 700, "style": "normal", "data": faceData(nunito)},
			{"weight": 400, "style": "normal", "unicode_range": "U+0000-00FF", "data": faceData(inter)},
		}})
	if isErr || out["version"] != float64(1) || out["promoted"] != true || out["created_by"] != "op-acme" {
		t.Fatalf("create: %s", text)
	}
	def := out["definition"].(map[string]any)
	faces := def["faces"].([]any)
	first := faces[0].(map[string]any)
	if len(faces) != 2 || first["weight"] != float64(400) || first["sha256"] != shaOf(inter) || first["size"] != float64(len(inter)) {
		t.Errorf("faces stored as %v, want sorted by weight, named by hash", faces)
	}
	if strings.Contains(text, faceData(inter)[:64]) {
		t.Error("a face's bytes travel in the definition")
	}
	// The same family in the other order hashes the same.
	again, _, _ := runFont(t, tool, ctx, map[string]any{"op": "create", "name": "acme-sans", "family": "Acme Sans", "license": "OFL-1.1",
		"faces": []map[string]any{
			{"weight": 400, "style": "normal", "unicode_range": "U+0000-00FF", "sha256": shaOf(inter)},
			{"weight": 700, "style": "normal", "sha256": shaOf(nunito)},
		}})
	if again["content_sha256"] != out["content_sha256"] {
		t.Errorf("content hash depends on face order: %v vs %v", again["content_sha256"], out["content_sha256"])
	}
	// fork keeps the parent's faces and takes a new license.
	fork, text, isErr := runFont(t, tool, ctx, map[string]any{"op": "fork", "name": "acme-sans", "license": "proprietary: licensed to Acme"})
	if isErr || fork["promoted"] != false || fork["version"] != float64(3) {
		t.Fatalf("fork: %s", text)
	}
	if got := fork["definition"].(map[string]any); got["license"] != "proprietary: licensed to Acme" || len(got["faces"].([]any)) != 2 {
		t.Errorf("fork definition: %v", got)
	}
	// face returns the bytes; usage counts each file once.
	face, text, isErr := runFont(t, tool, ctx, map[string]any{"op": "face", "sha256": shaOf(inter)})
	if isErr || face["data"] != faceData(inter) {
		t.Errorf("face: %.200s", text)
	}
	list, _, _ := runFont(t, tool, ctx, map[string]any{"op": "list"})
	if list["used_bytes"] != float64(len(inter)+len(nunito)) || list["limit_bytes"] != float64(fluid.MaxTenantFontBytes) {
		t.Errorf("list usage: %v", list)
	}
	if got, _, _ := runFont(t, tool, ctx, map[string]any{"op": "get", "name": "acme-sans"}); got["version"] != float64(2) || got["active"] != true {
		t.Errorf("active version: %v", got)
	}
}

func TestFontDef_RefusesEveryBadFamilyFaceAndName(t *testing.T) {
	tool := fontDefFixture(t)
	ctx := fontOperatorCtx("acme")
	good := faceData(bundledWOFF2(t, "inter"))
	ttf := make([]byte, 64)
	binary.BigEndian.PutUint32(ttf, 0x00010000)
	mk := func(over map[string]any) map[string]any {
		in := map[string]any{"op": "create", "name": "brand", "family": "Brand", "license": "OFL-1.1",
			"faces": []map[string]any{{"weight": 400, "style": "normal", "data": good}}}
		for k, v := range over {
			in[k] = v
		}
		return in
	}
	face := func(f map[string]any) map[string]any { return mk(map[string]any{"faces": []map[string]any{f}}) }
	nine := make([]map[string]any, 9)
	for i := range nine {
		nine[i] = map[string]any{"weight": 100 + i*100, "style": "normal", "data": good}
	}
	for _, c := range []struct {
		in   map[string]any
		want string
	}{
		{mk(map[string]any{"name": "sans"}), "bundled font role"},
		{mk(map[string]any{"name": "inter"}), "bundled font role"},
		{mk(map[string]any{"name": "Brand"}), "lower-case letters"},
		{mk(map[string]any{"name": ""}), "missing required field: name"},
		{mk(map[string]any{"license": ""}), "license is required"},
		{mk(map[string]any{"family": `Brand"; }`}), "family"},
		{mk(map[string]any{"faces": []map[string]any{}}), "faces: 1 to 8"},
		{mk(map[string]any{"faces": nine}), "faces: 1 to 8"},
		{face(map[string]any{"weight": 950, "style": "normal", "data": good}), "weight 950"},
		{face(map[string]any{"weight": 400, "style": "oblique", "data": good}), "style"},
		{face(map[string]any{"weight": 400, "style": "normal", "unicode_range": "U+ZZ", "data": good}), "unicode_range"},
		{face(map[string]any{"weight": 400, "style": "normal"}), "data (a WOFF2 file as base64) or sha256"},
		{face(map[string]any{"weight": 400, "style": "normal", "data": good, "sha256": strings.Repeat("a", 64)}), "not both"},
		{face(map[string]any{"weight": 400, "style": "normal", "data": "%%%"}), "not standard base64"},
		{face(map[string]any{"weight": 400, "style": "normal", "data": faceData(ttf)}), "not WOFF2"},
		{face(map[string]any{"weight": 400, "style": "normal", "data": faceData(make([]byte, fluid.MaxFontFaceBytes+3))}), "over"},
		{face(map[string]any{"weight": 400, "style": "normal", "sha256": "ABC"}), "64 lower-case hex"},
		{face(map[string]any{"weight": 400, "style": "normal", "sha256": strings.Repeat("a", 64)}), "not found"},
		{mk(map[string]any{"faces": []map[string]any{{"weight": 400, "style": "normal", "data": good}, {"weight": 400, "style": "normal", "data": good}}}), "named twice"},
		{mk(map[string]any{"extra": 1}), "unknown field"},
	} {
		wantFontRefused(t, tool, ctx, c.in, c.want)
	}
	if list, _, _ := runFont(t, tool, ctx, map[string]any{"op": "list"}); len(list["names"].([]any)) != 0 || list["used_bytes"] != float64(0) {
		t.Errorf("a refused create stored something: %v", list)
	}
}

// Another tenant's version, name and face hash all read as not found, and its
// usage is its own.
func TestFontDef_AnotherTenantsFontNeverResolves(t *testing.T) {
	tool := fontDefFixture(t)
	inter := bundledWOFF2(t, "inter")
	out, text, isErr := runFont(t, tool, fontOperatorCtx("acme"), map[string]any{"op": "create", "name": "brand", "family": "Brand", "license": "OFL-1.1",
		"faces": []map[string]any{{"weight": 400, "style": "normal", "data": faceData(inter)}}})
	if isErr {
		t.Fatalf("acme create: %s", text)
	}
	beta := fontOperatorCtx("beta")
	id := out["def_id"]
	for _, in := range []map[string]any{
		{"op": "get", "def_id": id},
		{"op": "get", "name": "brand"},
		{"op": "promote", "def_id": id},
		{"op": "retire", "def_id": id, "retired": true},
		{"op": "fork", "name": "brand", "parent_def_id": id},
		{"op": "face", "sha256": shaOf(inter)},
		{"op": "create", "name": "brand", "family": "Brand", "license": "OFL-1.1",
			"faces": []map[string]any{{"weight": 400, "style": "normal", "sha256": shaOf(inter)}}},
	} {
		wantFontRefused(t, tool, beta, in, "not found")
	}
	if list, _, _ := runFont(t, tool, beta, map[string]any{"op": "list"}); len(list["names"].([]any)) != 0 || list["used_bytes"] != float64(0) {
		t.Errorf("beta sees acme's fonts: %v", list)
	}
}

// D25: no agent writes or reads a FontDef through the tool, and a member's
// principal is refused even where a surface forgot its gate.
func TestFontDef_RefusesARunAndAMember(t *testing.T) {
	tool := fontDefFixture(t)
	inRun := tools.WithRunID(fontOperatorCtx("acme"), "r_agent")
	wantFontRefused(t, tool, inRun, map[string]any{"op": "list"}, "not available inside a run")
	wantFontRefused(t, tool, inRun, map[string]any{"op": "create", "name": "brand"}, "not available inside a run")
	member := auth.WithPrincipal(tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "acme"}),
		auth.Principal{TenantID: "acme", Subject: "m", Scopes: []string{auth.ScopeRunsCreate}})
	wantFontRefused(t, tool, member, map[string]any{"op": "list"}, "needs "+auth.ScopeTenant)
}

// D27: a tenant's stored font bytes stop at 32 MiB; a reused file is free.
func TestFontDef_TenantQuotaRefusesTheFaceOverIt(t *testing.T) {
	tool := fontDefFixture(t)
	ctx := fontOperatorCtx("acme")
	// Distinct valid containers of about 790 KB: the bundled Inter face with
	// a 600 KiB private block appended (numbered, so each hashes
	// differently), which CheckWOFF2 still takes. Fonts of seven such faces
	// fill the 32 MiB bound in a few creates.
	base := bundledWOFF2(t, "inter")
	variant := func(i int) []byte {
		b := append(append([]byte(nil), base...), make([]byte, 600<<10)...)
		be := binary.BigEndian
		be.PutUint32(b[8:], uint32(len(b)))
		be.PutUint32(b[40:], uint32(len(base)))
		be.PutUint32(b[44:], uint32(600<<10))
		be.PutUint32(b[len(base):], uint32(i))
		return b
	}
	used, made := 0, 0
	for font := 0; font < 10; font++ {
		var faces []map[string]any
		for w := 1; w <= 7; w++ {
			faces = append(faces, map[string]any{"weight": w * 100, "style": "normal", "data": faceData(variant(made))})
			made++
		}
		in := map[string]any{"op": "create", "name": "f" + string(rune('a'+font)), "family": "F", "license": "OFL-1.1", "faces": faces}
		_, text, isErr := runFont(t, tool, ctx, in)
		if isErr {
			if !strings.Contains(text, "font_quota") {
				t.Fatalf("font %d: %s", font, text)
			}
			if used+7*len(variant(0)) <= fluid.MaxTenantFontBytes {
				t.Fatalf("refused at %d bytes, under the bound: %s", used, text)
			}
			return
		}
		used += 7 * len(variant(0))
	}
	t.Fatalf("stored %d bytes without reaching the bound", used)
}
