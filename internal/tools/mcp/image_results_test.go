package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// image_results: model hands a server's image blocks to the model beside the
// line each leaves in the text. Without it, for a failed call, and for a
// resource holding a picture, nothing is shown.
func TestMCPTool_ImageResultsShowsPicturesOnlyWhereAsked(t *testing.T) {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 6, 4))); err != nil {
		t.Fatal(err)
	}
	data := base64.StdEncoding.EncodeToString(b.Bytes())
	pic := `{"type":"image","mimeType":"image/png","data":"` + data + `"}`
	blob := `{"type":"resource","resource":{"uri":"file:///a.png","mimeType":"image/png","blob":"` + data + `"}}`
	text := `{"type":"text","text":"clicked"}`
	for name, tc := range map[string]struct {
		result string
		show   bool
		want   int
	}{
		"shown":                     {`{"content":[` + text + `,` + pic + `,` + pic + `]}`, true, 2},
		"more than a call may show": {`{"content":[` + text + strings.Repeat(`,`+pic, 9) + `]}`, true, tools.MaxResultImages},
		"by default":                {`{"content":[` + text + `,` + pic + `]}`, false, 0},
		"a failed call":             {`{"content":[` + text + `,` + pic + `],"isError":true}`, true, 0},
		"a resource's blob":         {`{"content":[` + text + `,` + blob + `]}`, true, 0},
		"not base64":                {`{"content":[` + text + `,{"type":"image","data":"%%"}]}`, true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			c := &scriptCaller{list: flightsList, result: tc.result}
			p := NewPool(func(_, _ string) (Caller, error) { return c, nil }, nil, nil)
			p.SetResultPolicy(func(_, _ string) ResultPolicy { return ResultPolicy{ShowImages: tc.show} })
			tool := NewTool(p, "flights", ToolDescriptor{Name: "status"})
			// Through the dispatcher, as a run calls it.
			res, err := tools.NewDispatcher([]tools.Tool{tool}).Call(t.Context(), tool.Name(), json.RawMessage(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Images) != tc.want {
				t.Errorf("%d pictures, want %d: %s", len(res.Images), tc.want, res.Text)
			}
			if tc.want > 0 && (res.IsError || !bytes.Equal(res.Images[0].Data, b.Bytes())) {
				t.Errorf("picture 1 is not the server's: %+v", res)
			}
			// Each file's line stays (this ctx has no inbox to keep it in).
			if !strings.Contains(res.Text, "clicked") || !strings.Contains(res.Text, "not kept") {
				t.Errorf("text = %q", res.Text)
			}
		})
	}
}
