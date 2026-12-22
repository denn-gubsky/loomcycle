package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/speech"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

type mediaFakeSounds struct {
	file []byte
	errs []error
	reqs []providers.GenerateAudioRequest
}

func (e *mediaFakeSounds) GenerateAudio(_ context.Context, r providers.GenerateAudioRequest) (providers.GenerateAudioResponse, error) {
	n := len(e.reqs)
	e.reqs = append(e.reqs, r)
	if n < len(e.errs) && e.errs[n] != nil {
		return providers.GenerateAudioResponse{}, e.errs[n]
	}
	return providers.GenerateAudioResponse{Audio: e.file, SeedSent: true, CredentialSource: "operator"}, nil
}

// testSound is a WAV of so many milliseconds of silence, a tone and silence.
func testSound(t *testing.T, before, tone, after int) []byte {
	t.Helper()
	var pcm []byte
	for i := range (before + tone + after) * 8 {
		v := int16(0)
		if i >= before*8 && i < (before+tone)*8 {
			v = int16(8000 * math.Cos(float64(i)))
		}
		pcm = append(pcm, byte(v), byte(v>>8))
	}
	b, err := speech.WriteWAV(speech.Format{SampleRate: 8000, Channels: 1, BitsPerSample: 16}, pcm)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newSoundRig(t *testing.T) (*mediaRig, *mediaFakeSounds) {
	t.Helper()
	r := newMediaRig(t)
	r.tool.Config.Profiles["fx"] = config.MediaProfile{Model: "s", Makes: "sound", About: "Effects", MaxSeconds: 10}
	r.tool.Config.Defaults["sound"] = "fx"
	e := &mediaFakeSounds{file: testSound(t, 500, 200, 1300)}
	r.tool.Engines["fx"] = MediaEngine{Provider: "local", Model: "sfx", Sounds: e}
	return r, e
}

func soundArgs(extra string) string {
	return `{"op":"generate","makes":"sound","prompt":"` + mediaPrompt + `"` + extra + `}`
}

func TestMedia_KeepsASoundItsRecordAndItsBill(t *testing.T) {
	r, e := newSoundRig(t)
	a, res := r.call(t, soundArgs(`,"seconds":3,"seed":7,"alt":"Button tap"`))
	if res.IsError || len(a.Files) != 1 {
		t.Fatalf("result = %s", res.Text)
	}
	f := a.Files[0]
	if f.Ref != "volume:inbox:generated/button-tap.wav" || f.MediaType != "audio/wav" || f.Finished == nil || !*f.Finished || math.Abs(f.Seconds-0.263) > 0.002 {
		t.Errorf("file = %s", res.Text)
	}
	if strings.Contains(res.Text, "width") || strings.Contains(res.Text, "has_alpha") {
		t.Errorf("a sound is said to have a picture's parts: %s", res.Text)
	}
	if q := e.reqs[0]; q.Model != "sfx" || q.Prompt != mediaPrompt || q.Seconds != 3 || *q.Seed != 7 {
		t.Errorf("asked = %+v", q)
	}
	// Billed is what the engine made, before the silence was cut.
	c := r.ledger.charges
	if len(c) != 1 || c[0].Purpose != store.UsagePurposeSoundGeneration || c[0].Seconds != 2 || c[0].Pieces != 1 {
		t.Errorf("charges = %+v", c)
	}
	if a.Left.AudioSeconds == nil || *a.Left.AudioSeconds != 598 || a.Left.Pictures != 20 {
		t.Errorf("left = %s", res.Text)
	}
	row, ok := r.prov.get("t1", inbox.ProvenanceVolume(r.ctx, "r1"), "generated/button-tap.wav")
	if !ok || row.Generated == nil || row.Generated.Finished == nil || !*row.Generated.Finished || row.Generated.Prompt != mediaPrompt {
		t.Errorf("record = %+v", row)
	}
}

func TestMedia_ASoundIsLeftAsMadeWhenAsked(t *testing.T) {
	r, _ := newSoundRig(t)
	a, res := r.call(t, soundArgs(`,"seconds":3,"finish":false`))
	if res.IsError || a.Files[0].Seconds != 2 || *a.Files[0].Finished || len(a.Notes) != 0 {
		t.Errorf("result = %s", res.Text)
	}
}

func TestMedia_ASilentSoundIsKeptAndNoted(t *testing.T) {
	r, e := newSoundRig(t)
	e.file = testSound(t, 1000, 0, 0)
	a, res := r.call(t, soundArgs(`,"seconds":1,"to_model":true`))
	if res.IsError || *a.Files[0].Finished || len(a.Notes) != 2 || !strings.Contains(a.Notes[0], "is silent") || !strings.Contains(a.Notes[1], "a sound") || len(res.Images) != 0 {
		t.Errorf("result = %s", res.Text)
	}
}

// An engine that streams its WAV leaves the sizes out of the header.
func TestMedia_ASoundWithNoSizesGetsThem(t *testing.T) {
	r, e := newSoundRig(t)
	for _, at := range []int{4, 40} {
		copy(e.file[at:], "\xff\xff\xff\xff")
	}
	a, res := r.call(t, soundArgs(`,"seconds":3,"finish":false`))
	if res.IsError || a.Files[0].Seconds != 2 {
		t.Errorf("result = %s", res.Text)
	}
}

func TestMedia_ASoundThatIsNoSoundIsRefusedAndPaid(t *testing.T) {
	r, e := newSoundRig(t)
	e.file = []byte("<html>SECRET</html>")
	_, res := r.call(t, soundArgs(`,"seconds":3`))
	if !res.IsError || !strings.Contains(res.Text, "media_type_refused") || strings.Contains(res.Text, "SECRET") {
		t.Errorf("result = %s", res.Text)
	}
	if c := r.ledger.charges; len(c) != 1 || c[0].Seconds != 3 {
		t.Errorf("charges = %+v, want the seconds asked for", c)
	}
}

func TestMedia_ASoundCallIsCheckedBeforeSpending(t *testing.T) {
	r, e := newSoundRig(t)
	for args, part := range map[string]string{
		soundArgs(""):                                         "seconds is required",
		soundArgs(`,"seconds":0.1`):                           "0.5 to 10",
		soundArgs(`,"seconds":11`):                            "0.5 to 10",
		soundArgs(`,"seconds":-3`):                            "0.5 to 10",
		soundArgs(`,"seconds":3,"aspect":"1:1"`):              "for pictures",
		soundArgs(`,"seconds":3,"references":["volume:a:b"]`): "for pictures",
		soundArgs(`,"seconds":3,"to":{"document":{"scope":"tenant","chunk_id":"c"}}`): "holds no sound",
		genArgs(`,"seconds":3`):    "for sounds",
		genArgs(`,"finish":false`): "for sounds",
	} {
		r.refused(t, args, "invalid_input", part)
	}
	r.agent(&config.AgentMedia{MaxAudioSecondsPerRun: 5})
	r.refused(t, soundArgs(`,"seconds":3,"count":2`), "media_run_cap", "max_audio_seconds_per_run is 5 for this run", "0 used, 6 asked")
	if len(e.reqs) != 0 {
		t.Errorf("the engine was asked %d times", len(e.reqs))
	}
	// A picture takes nothing of the seconds, and the other way round.
	r.tool.Config.MaxPicturesPerRun = 0
	if _, res := r.call(t, soundArgs(`,"seconds":3`)); res.IsError {
		t.Error(res.Text)
	}
}

func TestMedia_ASoundThatFailedGivesItsSecondsBack(t *testing.T) {
	r, e := newSoundRig(t)
	e.errs = []error{providers.ErrGenerationUnknown, context.Canceled}
	_, res := r.call(t, soundArgs(`,"seconds":3`))
	if !strings.Contains(res.Text, "generation_unknown") || !strings.Contains(res.Text, "the sound may have been made") {
		t.Error(res.Text)
	}
	r.call(t, soundArgs(`,"seconds":4`))
	b, _ := mediaBudgetFor(r.ctx)
	if run, _ := b.used("r1"); run.seconds != 3 {
		t.Errorf("used %+v, want the 3 s of the call with no answer only", run)
	}
}

func TestMedia_ProfilesTellOfSounds(t *testing.T) {
	r, _ := newSoundRig(t)
	_, res := r.call(t, `{"op":"profiles"}`)
	for _, want := range []string{`"max_seconds":10`, `"max_audio_seconds_per_run":600`, `"audio_seconds":600`} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("%s does not say %s", res.Text, want)
		}
	}
	_, res = r.call(t, soundArgs(`,"seconds":3,"dry_run":true`))
	if res.IsError || !strings.Contains(res.Text, `"seconds":3`) || strings.Contains(res.Text, "width") {
		t.Errorf("dry run = %s", res.Text)
	}
}

// newMusicRig offers a profile that makes music, answered with a piece whose
// middle repeats after 16 seconds.
func newMusicRig(t *testing.T) (*mediaRig, *mediaFakeSounds) {
	t.Helper()
	r, e := newSoundRig(t)
	r.tool.Config.Profiles["score"] = config.MediaProfile{Model: "m", Makes: "music", MaxSeconds: 120}
	r.tool.Config.Defaults["music"] = "score"
	r.tool.Engines["score"] = MediaEngine{Provider: "cloud", Model: "lyria", Sounds: e}
	e.file = testMusic(t, "xyabcdefghabcdefghpqrs")
	return r, e
}

// testMusic is a WAV of one bar of two seconds for each letter, the same notes
// for the same letter.
func testMusic(t *testing.T, bars string) []byte {
	t.Helper()
	const rate = 8000
	var pcm []byte
	for _, bar := range bars {
		for beat := range 4 {
			f := 200 + float64((int(bar)*7919+beat*104729)%1500)
			for i := range rate / 2 {
				at := float64(i) / rate
				v := int16(12000 * math.Sin(2*math.Pi*f*at) * math.Exp(-at*4))
				pcm = append(pcm, byte(v), byte(v>>8))
			}
		}
	}
	b, err := speech.WriteWAV(speech.Format{SampleRate: rate, Channels: 1, BitsPerSample: 16}, pcm)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func musicArgs(extra string) string {
	return `{"op":"generate","makes":"music","prompt":"calm piano"` + extra + `}`
}

func TestMedia_MusicIsKeptAsMadeWithItsLoop(t *testing.T) {
	r, e := newMusicRig(t)
	a, res := r.call(t, musicArgs(`,"seconds":40,"loop":true,"alt":"Level one"`))
	if res.IsError || a.Files[0].Seconds != 44 || a.Files[0].Finished != nil {
		t.Fatalf("result = %s", res.Text)
	}
	var l *store.GeneratedLoop
	if err := json.Unmarshal(a.Files[0].Loop, &l); err != nil || l == nil || math.Abs(l.End-l.Start-16) > 0.002 || l.Match < 0.9 {
		t.Errorf("loop = %s", a.Files[0].Loop)
	}
	if q := e.reqs[0]; !q.Instrumental || q.Seconds != 40 {
		t.Errorf("asked = %+v", q)
	}
	if c := r.ledger.charges[0]; c.Purpose != store.UsagePurposeMusicGeneration || c.Seconds != 44 {
		t.Errorf("charge = %+v", c)
	}
	row, _ := r.prov.get("t1", inbox.ProvenanceVolume(r.ctx, "r1"), "generated/level-one.wav")
	if row.Generated == nil || row.Generated.Loop == nil || *row.Generated.Loop != *l {
		t.Errorf("record = %+v", row.Generated)
	}
	data, err := readVolumeBytes(r.ctx, dataRef{raw: a.Files[0].Ref, kind: refVolume, volume: "inbox", path: "generated/level-one.wav"}, 1<<20)
	if err != nil || !bytes.Equal(data, e.file) {
		t.Errorf("the file was changed (%v)", err)
	}
}

func TestMedia_MusicWithNoLoopSaysWhy(t *testing.T) {
	r, e := newMusicRig(t)
	e.file = testMusic(t, "abc")
	a, res := r.call(t, musicArgs(`,"seconds":6,"loop":true,"instrumental":false`))
	if res.IsError || string(a.Files[0].Loop) != "null" || len(a.Notes) != 1 || !strings.Contains(a.Notes[0], "too short") {
		t.Errorf("result = %s", res.Text)
	}
	if e.reqs[0].Instrumental {
		t.Error("instrumental: false was not passed on")
	}
	a, res = r.call(t, musicArgs(`,"seconds":6`))
	if res.IsError || a.Files[0].Loop != nil || len(a.Notes) != 0 {
		t.Errorf("no loop was asked for: %s", res.Text)
	}
}

func TestMedia_MusicWithNoLengthHoldsTheLongest(t *testing.T) {
	r, e := newMusicRig(t)
	r.agent(&config.AgentMedia{MaxAudioSecondsPerRun: 130})
	if _, res := r.call(t, musicArgs("")); res.IsError || e.reqs[0].Seconds != 0 {
		t.Fatalf("%s, asked %+v", res.Text, e.reqs)
	}
	r.refused(t, musicArgs(""), "media_run_cap", "44 used, 120 asked")
	for args, part := range map[string]string{
		musicArgs(`,"seconds":121`):                   "0.5 to 120",
		musicArgs(`,"seconds":9,"finish":true`):       "kept as the engine made it",
		soundArgs(`,"seconds":3,"loop":true`):         "loop is for music",
		soundArgs(`,"seconds":3,"instrumental":true`): "instrumental is for music",
		genArgs(`,"loop":true`):                       "for sounds and music",
	} {
		r.refused(t, args, "invalid_input", part)
	}
}
