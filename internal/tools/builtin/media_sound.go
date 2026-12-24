package builtin

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/sound"
	"github.com/denn-gubsky/loomcycle/internal/speech"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// Sounds and music of Media op=generate (RFC IT §4.7).

// mediaMinSeconds is the shortest sound a call may ask for: engines make
// nothing useful below it.
const mediaMinSeconds = 0.5

// mediaSoundTypes are the files kept, all of which a browser plays.
var mediaSoundTypes = map[string]bool{media.TypeWAV: true, media.TypeMP3: true, media.TypeOgg: true}

// planAudio checks what only a sound or music takes. It returns what is wrong
// and what to do about it, "" for nothing.
func (p *mediaPlan) planAudio() (what, fix string) {
	in := p.in
	switch {
	case in.Aspect != "", in.Size != "", in.Transparent, len(in.References) > 0:
		return "aspect, size, transparent and references are for pictures", "Leave them out."
	case in.To != nil && in.To.Document != nil:
		return "to: a chunk holds no sound or music", "Copy it into a volume, or leave to out and use the file in the inbox."
	case !p.music() && in.Loop:
		return "loop is for music; no engine here makes a sound that repeats without a seam", "Leave it out. With finish: false the sound keeps its ends as made."
	case !p.music() && in.Instrumental != nil:
		return "instrumental is for music", "Say in the prompt what is heard."
	case p.music() && in.Finish != nil:
		return "finish is for a sound; music is kept as the engine made it", "Leave it out."
	case p.music() && in.Seconds == 0:
	case in.Seconds == 0:
		return "seconds is required", fmt.Sprintf("Say how long the sound is, %g to %d.", mediaMinSeconds, p.profile.MaxSeconds)
	case math.IsNaN(in.Seconds), in.Seconds < mediaMinSeconds, in.Seconds > float64(p.profile.MaxSeconds):
		return fmt.Sprintf("seconds must be %g to %d for profile %q", mediaMinSeconds, p.profile.MaxSeconds, p.name), ""
	}
	return "", ""
}

// mediaLongest is the longest answer to a call for so many seconds that is
// believed. A file's length is what its header says, and the bill and the
// limits are read from it.
func mediaLongest(seconds float64) float64 { return 2*seconds + 10 }

// soundCounts is what a sound of so many seconds bills as.
func soundCounts(prompt string, seconds float64) config.GenerationCounts {
	return config.GenerationCounts{TextInput: utf8.RuneCountInString(prompt)/3 + 1, Pieces: 1, Seconds: seconds}
}

// checkSound types an engine's sound by its bytes and finishes a WAV, unless
// the call said not to. A PCM WAV is always written anew, with a header a
// browser can read: an engine that streams leaves its sizes out. longest is the
// most seconds that are believed; a file that says more is refused.
func checkSound(b []byte, finish bool, longest float64) (out mediaChecked, err error) {
	done := false
	f, pcm, wavErr := speech.ParseWAV(b)
	if wavErr == nil {
		seconds := float64(len(pcm)/f.BlockAlign()) / float64(f.SampleRate)
		if seconds > longest {
			return out, tooLong(seconds, longest)
		}
		out.billed = seconds
		if finish {
			finished, err := sound.Finish(f, pcm)
			switch {
			case errors.Is(err, sound.ErrSilent):
				out.note = "is silent; say in the prompt what is heard"
			case err != nil:
				return out, err
			default:
				pcm, done = finished, true
			}
		}
		if b, err = speech.WriteWAV(f, pcm); err != nil {
			return out, err
		}
	}
	info, clean, err := media.CheckSound(b, providers.MaxGeneratedAudioBytes)
	if errors.Is(err, media.ErrDuration) { // its text is advice to a person
		return out, errors.New("it does not say how long it is")
	}
	if err != nil {
		return out, err
	}
	if !mediaSoundTypes[info.MediaType] {
		return out, fmt.Errorf("%s is not WAV, MP3 or Ogg", info.MediaType)
	}
	out.mediaType, out.data = info.MediaType, clean
	out.seconds = float64(info.DurationMS) / 1000
	if out.seconds > longest {
		return out, tooLong(out.seconds, longest)
	}
	if wavErr != nil {
		out.billed = out.seconds
		if finish {
			out.note = "was kept as the engine made it: only a PCM WAV can be trimmed and levelled"
		}
	}
	out.finished = &done
	return out, nil
}

// musicLeast is about the least a music model makes, whatever is asked, and
// musicLongest the longest piece that is believed.
const (
	musicLeast   = 45
	musicLongest = config.MediaMaxMusicSeconds + 60
)

// musicHold is the seconds held for a piece until its real length is known.
func (p *mediaPlan) musicHold() float64 {
	most := float64(p.profile.MaxSeconds)
	if p.in.Seconds == 0 {
		return most
	}
	return math.Min(math.Max(p.in.Seconds, musicLeast), most)
}

// checkMusic types an engine's music by its bytes. The file is kept as it came:
// Google asks that the C2PA record in it, which says that a model made it,
// stays. The copy a surface pins has none.
func checkMusic(b []byte) (out mediaChecked, err error) {
	info, _, err := media.CheckSound(b, providers.MaxGeneratedAudioBytes)
	if errors.Is(err, media.ErrDuration) {
		return out, errors.New("it does not say how long it is")
	}
	if err != nil {
		return out, err
	}
	if !mediaSoundTypes[info.MediaType] {
		return out, fmt.Errorf("%s is not WAV, MP3 or Ogg", info.MediaType)
	}
	out.seconds = float64(info.DurationMS) / 1000
	if out.seconds > musicLongest {
		return out, tooLong(out.seconds, musicLongest)
	}
	out.mediaType, out.data, out.billed = info.MediaType, b, out.seconds
	return out, nil
}

// findLoop looks for a stretch of the music that repeats, or notes why there is
// none. It takes seconds of one processor and tens of megabytes, so one piece
// is searched at a time, and none for a run that has ended. A tenant has one
// piece in the line at a time, so its many do not hold up another's.
func (m *Media) findLoop(ctx context.Context, made *mediaChecked) {
	leave, err := m.loops.take(ctx, "tenant "+tools.RunIdentity(ctx).TenantID)
	if err == nil {
		defer leave()
		if leave, err = m.loops.take(ctx, "all"); err == nil {
			defer leave()
		}
	}
	if err != nil {
		made.note = "has no loop: the run was ended before one was looked for"
		return
	}
	x, rate, err := sound.Samples(made.data)
	if err == nil && float64(len(x))/float64(rate) < 0.9*math.Min(made.seconds, sound.MaxHeard) {
		err = errors.New("it stops early")
	}
	if err != nil {
		made.note = "has no loop: it could not be decoded"
		return
	}
	l, why := sound.FindLoop(x, rate)
	if why != "" {
		made.note = "has no loop: " + why
		return
	}
	made.loop = &store.GeneratedLoop{Start: roundTo(l.Start, 1e6), End: roundTo(l.End, 1e6), Match: roundTo(l.Match, 100)}
}

// mediaTurns are locks by name, each there only while someone holds or waits
// for it, and waited for no longer than the caller's ctx.
type mediaTurns struct {
	mu sync.Mutex
	of map[string]*mediaTurn
}

type mediaTurn struct {
	slot  chan struct{}
	users int
}

func (t *mediaTurns) take(ctx context.Context, name string) (leave func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t.mu.Lock()
	turn := t.of[name]
	if turn == nil {
		if t.of == nil {
			t.of = map[string]*mediaTurn{}
		}
		turn = &mediaTurn{slot: make(chan struct{}, 1)}
		t.of[name] = turn
	}
	turn.users++
	t.mu.Unlock()
	gone := func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if turn.users--; turn.users == 0 {
			delete(t.of, name)
		}
	}
	select {
	case turn.slot <- struct{}{}:
		return func() { <-turn.slot; gone() }, nil
	case <-ctx.Done():
		gone()
		return nil, ctx.Err()
	}
}

func roundTo(v, parts float64) float64 { return math.Round(v*parts) / parts }

func tooLong(seconds, longest float64) error {
	return fmt.Errorf("it says it is %s s long, and more than %s s is not believed for this call", trimFloat(seconds), trimFloat(longest))
}

// trimFloat writes v to a tenth, without a zero after the point.
func trimFloat(v float64) string { return strconv.FormatFloat(math.Round(v*10)/10, 'f', -1, 64) }
