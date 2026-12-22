package media

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestCheckSound_TakesShortSoundsEveryBrowserDecodes(t *testing.T) {
	for name, want := range map[string]error{
		"tags.mp3": nil, "tags.opus": nil, "list.wav": nil, "aac.m4a": nil,
		"h264-aac.mp4": ErrTypeRefused, "vp9-opus.webm": ErrTypeRefused, "plain.webp": ErrTypeRefused,
	} {
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		info, err := CheckSound(b, 10*time.Second)
		if !errors.Is(err, want) || want == nil && info.DurationMS <= 0 {
			t.Errorf("%s: %+v, %v; want %v", name, info, err, want)
		}
		if want != nil {
			continue
		}
		if _, err := CheckSound(b, time.Duration(info.DurationMS-1)*time.Millisecond); !errors.Is(err, ErrDuration) {
			t.Errorf("%s: a sound past the longest gave %v", name, err)
		}
	}
}
