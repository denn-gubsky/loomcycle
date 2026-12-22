package http

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
)

// RFC IR ruling R4: a clip larger than any other document call may be reaches
// the store over HTTP, nothing else that large does, and the asset route
// serves pictures only.
func TestDocumentRoute_TakesALargeClipAndNothingElseAsLarge(t *testing.T) {
	f := newBrowseFixture(t)
	alice := auth.Principal{TenantID: "tnt", Subject: "alice", Scopes: []string{auth.ScopeTenant}}
	const slow = time.Minute                                      // megabytes under the race detector
	b64 := base64.StdEncoding.EncodeToString(make([]byte, 7<<20)) // over 8 MiB as text
	asset := func(mt string) string {
		return fmt.Sprintf(`{"op":"set_asset","scope":"user","id":%q,"media_type":%q,"data":%q}`, f.secretChunk, mt, b64)
	}
	for name, c := range map[string]struct {
		body string
		want int
	}{
		"a picture":           {asset("image/png"), http.StatusBadRequest},
		"another op":          {fmt.Sprintf(`{"op":"import_md","scope":"user","media_type":"video/mp4","markdown":%q}`, b64), http.StatusBadRequest},
		"text beside a video": {strings.Replace(asset("text/plain"), "{", `{"note":"video/mp4",`, 1), http.StatusBadRequest},
	} {
		if rec := f.callWithin(t, slow, alice, "POST", "/v1/_document", c.body); rec.Code != c.want || !strings.Contains(rec.Body.String(), "too large") {
			t.Errorf("%s: %d %.200s", name, rec.Code, rec.Body)
		}
	}
	if rec := f.call(t, alice, "GET", "/v1/_document/asset/"+f.secretChunk+"?scope=user", ""); rec.Code != http.StatusOK {
		t.Fatalf("the picture before: %d", rec.Code)
	}
	if rec := f.callWithin(t, slow, alice, "POST", "/v1/_document", asset("video/mp4")); rec.Code != http.StatusOK {
		t.Fatalf("a clip: %d %.300s", rec.Code, rec.Body)
	}
	if rec := f.call(t, alice, "GET", "/v1/_document/asset/"+f.secretChunk+"?scope=user", ""); rec.Code != http.StatusNotFound {
		t.Errorf("the clip was served by the picture route: %d", rec.Code)
	}
}
