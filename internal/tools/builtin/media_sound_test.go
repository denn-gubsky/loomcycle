package builtin

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"os"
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
	if a.Left.AudioSeconds == nil || *a.Left.AudioSeconds != 597 || a.Left.Pictures != 20 {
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

// testClipFile is one of the files the clip checks are tested with.
func testClipFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../fluid/media/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestMedia_AnMP3OrOggSoundIsKeptAsMade(t *testing.T) {
	r, e := newSoundRig(t)
	for name, typ := range map[string]string{"tags.mp3": "audio/mpeg", "tags.opus": "audio/ogg"} {
		e.file = testClipFile(t, name)
		a, res := r.call(t, soundArgs(`,"seconds":1`))
		if res.IsError || a.Files[0].MediaType != typ || *a.Files[0].Finished || len(a.Notes) != 1 || a.Files[0].Seconds <= 0 {
			t.Errorf("%s: %s", name, res.Text)
		}
	}
}

// The length is the engine's word: it must not reach the bill unchecked.
func TestMedia_ASoundFarLongerThanAskedIsRefusedAndBilledAsAsked(t *testing.T) {
	r, e := newSoundRig(t)
	ogg := testClipFile(t, "tags.opus")
	last := bytes.LastIndex(ogg, []byte("OggS"))
	binary.LittleEndian.PutUint64(ogg[last+6:], 48000*80000)
	binary.LittleEndian.PutUint32(ogg[last+22:], 0)
	for name, file := range map[string][]byte{"wav": testSound(t, 0, 13000, 0), "ogg": ogg} {
		e.file, r.ledger.charges = file, nil
		_, res := r.call(t, soundArgs(`,"seconds":1`))
		if !res.IsError || !strings.Contains(res.Text, "media_type_refused") || !strings.Contains(res.Text, "more than 12 s is not believed") {
			t.Errorf("%s: %s", name, res.Text)
		}
		if c := r.ledger.charges; len(c) != 1 || c[0].Seconds != 1 {
			t.Errorf("%s: charges = %+v", name, c)
		}
	}
}

func TestMedia_SoundsLongerThanAskedStopAtTheLimit(t *testing.T) {
	r, e := newSoundRig(t)
	r.agent(&config.AgentMedia{MaxAudioSecondsPerRun: 5})
	e.file = testSound(t, 0, 4000, 0)
	a, res := r.call(t, soundArgs(`,"seconds":1,"count":4`))
	if len(e.reqs) != 1 || len(a.Files) != 1 || !strings.Contains(res.Text, "max_audio_seconds_per_run is 5 for this run: the files so far, and what is reserved, come to 7") {
		t.Errorf("asked %d times: %s", len(e.reqs), res.Text)
	}
	// Those not made are given back.
	if b, _ := mediaBudgetFor(r.ctx); b != nil {
		if run, _ := b.used("r1"); run.seconds != 4 {
			t.Errorf("used %+v", run)
		}
	}
}

func TestMedia_AShortAnswerStillUsesWhatWasAsked(t *testing.T) {
	r, e := newSoundRig(t)
	r.ledger.perSecond = 0.1
	e.file = testSound(t, 0, 10, 0)
	a, res := r.call(t, soundArgs(`,"seconds":4`))
	if res.IsError || *a.Left.AudioSeconds != 596 {
		t.Errorf("left = %s", res.Text)
	}
	// The price is of the real length.
	if c := r.ledger.charges[0]; c.Seconds != 0.01 || math.Abs(c.Cost-r.ledger.each-0.001) > 1e-9 {
		t.Errorf("charge = %+v", c)
	}
}
