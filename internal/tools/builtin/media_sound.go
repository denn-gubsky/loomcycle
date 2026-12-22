package builtin

import (
	"errors"
	"fmt"
	"math"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/sound"
	"github.com/denn-gubsky/loomcycle/internal/speech"
	"github.com/denn-gubsky/loomcycle/internal/store"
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

// soundCounts is what a sound of so many seconds bills as.
func soundCounts(prompt string, seconds float64) config.GenerationCounts {
	return config.GenerationCounts{TextInput: utf8.RuneCountInString(prompt)/3 + 1, Pieces: 1, Seconds: seconds}
}

// checkSound types an engine's sound by its bytes and finishes a WAV, unless
// the call said not to. A WAV is always written anew, with a header a browser
// can read: an engine that streams leaves its sizes out.
func checkSound(b []byte, finish bool) (out mediaChecked, err error) {
	done := false
	f, pcm, wavErr := speech.ParseWAV(b)
	if wavErr == nil {
		out.billed = float64(len(pcm)/f.BlockAlign()) / float64(f.SampleRate)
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
	if err != nil {
		return out, err
	}
	if !mediaSoundTypes[info.MediaType] {
		return out, fmt.Errorf("%s is not WAV, MP3 or Ogg", info.MediaType)
	}
	out.mediaType, out.data = info.MediaType, clean
	out.seconds = float64(info.DurationMS) / 1000
	if wavErr != nil {
		out.billed = out.seconds
		if finish {
			out.note = "was kept as the engine made it: only a PCM WAV can be trimmed and levelled"
		}
	}
	out.finished = &done
	return out, nil
}

// checkMusic types an engine's music by its bytes, and with loop looks for a
// stretch of it that repeats. The file is kept as it came: Google asks that the
// C2PA record in it, which says that a model made it, stays. A surface serves
// its own copy, without tags.
func checkMusic(b []byte, loop bool) (out mediaChecked, err error) {
	info, _, err := media.CheckSound(b, providers.MaxGeneratedAudioBytes)
	if err != nil {
		return out, err
	}
	if !mediaSoundTypes[info.MediaType] {
		return out, fmt.Errorf("%s is not WAV, MP3 or Ogg", info.MediaType)
	}
	out.mediaType, out.data = info.MediaType, b
	out.seconds = float64(info.DurationMS) / 1000
	out.billed = out.seconds
	if !loop {
		return out, nil
	}
	x, rate, err := sound.Samples(b)
	if err != nil {
		out.note = "has no loop: it could not be decoded"
		return out, nil
	}
	l, why := sound.FindLoop(x, rate)
	if why != "" {
		out.note = "has no loop: " + why
		return out, nil
	}
	out.loop = &store.GeneratedLoop{Start: roundTo(l.Start, 1e4), End: roundTo(l.End, 1e4), Match: roundTo(l.Match, 100)}
	return out, nil
}

func roundTo(v, parts float64) float64 { return math.Round(v*parts) / parts }
