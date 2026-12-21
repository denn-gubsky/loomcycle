package media

import (
	"os"
	"testing"
)

// CheckPicture reads hostile bytes: whatever they are, it must answer with a
// picture or a refusal, never panic.
func FuzzCheckPicture(f *testing.F) {
	for _, name := range []string{"plain.webp", "meta.avif", "seq.avif"} {
		if b, err := os.ReadFile("testdata/" + name); err == nil {
			f.Add(b)
		}
	}
	f.Add([]byte("\x89PNG\r\n\x1a\n"))
	f.Add([]byte("GIF89a\x01\x00\x01\x00\x80\x00\x00"))
	f.Add([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x02})
	f.Fuzz(func(t *testing.T, b []byte) {
		info, out, err := CheckPicture(b, PictureLimits(1<<20))
		if err == nil && (out == nil || info.MediaType == "") {
			t.Fatalf("accepted without output: %+v", info)
		}
		if err != nil && Code(err) == "" {
			t.Fatalf("refusal without a code: %v", err)
		}
	})
}
