package builtin

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
)

// Sounds an effect plays (RFC IR §11): pinned like other media, whole, and
// with no need of workspace.surface.media.video.

func soundTree(t *testing.T, src string) fluid.Tree {
	t.Helper()
	return pinTree(t, `{"id":"d","type":"sound","src":`+src+`}`)
}

func TestPinMedia_PinsASoundWithVideoOff(t *testing.T) {
	f := clipFixture(t)
	f.s.Config.Media.Video = false
	next := soundTree(t, vol("tags.mp3"))
	f.mustPin(t, fluid.Tree{}, next)
	m, b := f.kept(t, srcOf(t, next, "d", "src").Media)
	if m.MediaType != "audio/mpeg" || m.DurationMS < 900 || m.SHA256 != shaOf(b) {
		t.Errorf("kept %s of %d ms", m.MediaType, m.DurationMS)
	}
	if bytes.Contains(b, []byte("SECRETPLACE")) {
		t.Error("its tags were kept")
	}
	// The hash alone does for another tree.
	f.mustPin(t, fluid.Tree{}, soundTree(t, `{"media":"`+m.SHA256+`"}`))
	f.s.Config.Media.MaxSoundKB = 1
	if res, ok := f.s.pinMedia(f.ctx, "tnt", fluid.Tree{}, soundTree(t, `{"media":"`+m.SHA256+`"}`)); ok || !strings.Contains(res.Text, "media_too_large") {
		t.Errorf("a kept file past a sound's bounds: ok=%v %s", ok, res.Text)
	}
}

func TestPinMedia_RefusesASoundItCannotPlay(t *testing.T) {
	webm, err := os.ReadFile(filepath.Join("..", "..", "fluid", "media", "testdata", "vp9-opus.webm"))
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		file  string
		setup func(*pinFixture)
		want  string
	}{
		"a name that lies": {"lie.mp3", func(f *pinFixture) { f.write(t, "lie.mp3", webm) }, "media_type_refused"},
		"a video":          {"h264-aac.mp4", nil, "media_type_refused"},
		"an M4A":           {"aac.m4a", nil, "media_type_refused"},
		"not a sound":      {"en.vtt", nil, "media_type_refused"},
		"too large":        {"big.mp3", func(f *pinFixture) { f.write(t, "big.mp3", make([]byte, 512<<10+1)) }, "524288"},
		"too long": {"long.wav", func(f *pinFixture) {
			// Eleven seconds of silence: 8 kHz, one byte a sample.
			f.write(t, "long.wav", append([]byte("RIFF\xe4\x57\x01\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x40\x1f\x00\x00\x01\x00\x08\x00data\xc0\x57\x01\x00"), bytes.Repeat([]byte{128}, 11*8000)...))
		}, "media_duration"},
		"sounds off": {"tags.mp3", func(f *pinFixture) { off := false; f.s.Config.Media.Sounds = &off }, "sounds_off"},
	} {
		f := clipFixture(t)
		if c.setup != nil {
			c.setup(f)
		}
		res, ok := f.s.pinMedia(f.ctx, "tnt", fluid.Tree{}, soundTree(t, vol(c.file)))
		if ok || !strings.Contains(res.Text, c.want) {
			t.Errorf("%s: ok=%v %s, want %q", name, ok, res.Text, c.want)
		}
		if n := f.usage(t); n != 0 {
			t.Errorf("%s: %d bytes were kept", name, n)
		}
	}
}

// Switched off, a surface keeps the sounds it has and takes no new one.
func TestPinMedia_SoundsOffStopsNoOtherWrite(t *testing.T) {
	f := clipFixture(t)
	cur := soundTree(t, vol("tags.mp3"))
	f.mustPin(t, fluid.Tree{}, cur)
	off := false
	f.s.Config.Media.Sounds = &off
	f.mustPin(t, cur, soundTree(t, `{"media":"`+srcOf(t, cur, "d", "src").Media+`"}`))
	next := pinTree(t, `{"id":"new","type":"sound","src":{"file":"a.mp3"}}`)
	if res, ok := f.s.pinMedia(f.ctx, "tnt", cur, next); ok || !strings.Contains(res.Text, "sounds_off") {
		t.Errorf("a new sound: ok=%v %s", ok, res.Text)
	}
}
