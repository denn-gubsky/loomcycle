package builtin

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/sound"
	"github.com/denn-gubsky/loomcycle/internal/speech"
)

// Sounds of Media op=generate (RFC IT §4.7).

// mediaMinSeconds is the shortest sound a call may ask for: engines make
// nothing useful below it.
const mediaMinSeconds = 0.5

// mediaSoundTypes are the files kept, all of which a browser plays.
var mediaSoundTypes = map[string]bool{media.TypeWAV: true, media.TypeMP3: true, media.TypeOgg: true}

// planSound checks what only a sound takes. It returns what is wrong and what
// to do about it, "" for nothing.
func (p *mediaPlan) planSound() (what, fix string) {
	in := p.in
	switch {
	case in.Aspect != "", in.Size != "", in.Transparent, len(in.References) > 0:
		return "aspect, size, transparent and references are for pictures", "Leave them out."
	case in.To != nil && in.To.Document != nil:
		return "to: a chunk holds no sound", "Copy it into a volume, or leave to out and use the file in the inbox."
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

func tooLong(seconds, longest float64) error {
	return fmt.Errorf("it says it is %s s long, and more than %s s is not believed for this call", trimFloat(seconds), trimFloat(longest))
}

// trimFloat writes v to a tenth, without a zero after the point.
func trimFloat(v float64) string { return strconv.FormatFloat(math.Round(v*10)/10, 'f', -1, 64) }
