// Package media checks a picture a FluidUI surface pins from the store (RFC
// IR) before the runtime keeps it in the surface media store and serves it to
// a page: the type by its signature (never by a name or a declared type), the
// size, the dimensions and the frame count, all from headers and without
// decoding pixels; and it strips the metadata that carries where and how a
// photo was taken (Exif, XMP) so a pinned picture does not publish its
// owner's location.
//
// Only raster pictures in the formats every current browser shows are taken:
// PNG (APNG included), JPEG, GIF, WebP and AVIF. SVG is refused: a store
// source never takes it, since it is a document that can carry script and
// references, not a picture.
package media

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	_ "image/gif" // header readers for image.DecodeConfig
	_ "image/jpeg"
	_ "image/png"

	_ "golang.org/x/image/webp"
)

// Media types CheckPicture reports.
const (
	TypePNG  = "image/png"
	TypeJPEG = "image/jpeg"
	TypeGIF  = "image/gif"
	TypeWebP = "image/webp"
	TypeAVIF = "image/avif"
)

// The refusals, each the code a tool answers with. Every error CheckPicture returns
// wraps exactly one of them; Code names it.
var (
	ErrTypeRefused = errors.New("media_type_refused")
	ErrTooLarge    = errors.New("media_too_large")
	ErrDimensions  = errors.New("media_dimensions")
	ErrFrames      = errors.New("media_frames")
	ErrMalformed   = errors.New("media_malformed")
)

var codes = []error{ErrTypeRefused, ErrTooLarge, ErrDimensions, ErrFrames, ErrMalformed}

// Code is the refusal code err wraps, or "" when it wraps none.
func Code(err error) string {
	for _, c := range codes {
		if errors.Is(err, c) {
			return c.Error()
		}
	}
	return ""
}

func malformed(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrMalformed}, args...)...)
}

// Limits bound a picture. Every field must be set: a zero bound refuses,
// it never means "no bound".
type Limits struct {
	MaxBytes  int64
	MaxWidth  int
	MaxHeight int
	MaxPixels int64
	MaxFrames int
}

// PictureLimits are the RFC IR bounds for a picture of at most maxBytes:
// 16384 pixels a side, 100 megapixels, 2000 frames. The pixel bound is what
// keeps a small file that declares a huge canvas (a decompression bomb) from
// being handed to a browser to decode.
func PictureLimits(maxBytes int64) Limits {
	return Limits{MaxBytes: maxBytes, MaxWidth: 16384, MaxHeight: 16384, MaxPixels: 100_000_000, MaxFrames: 2000}
}

// Info is what CheckPicture learned of a picture. Frames is 1 for a still picture
// and 0 when the format does not say (an AVIF image sequence without a
// sample table).
type Info struct {
	MediaType string
	Width     int
	Height    int
	Frames    int
}

// SniffPicture is the media type b's signature shows, or "" when it is none
// of the pictures CheckPicture takes.
func SniffPicture(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return TypePNG
	case bytes.HasPrefix(b, []byte{0xFF, 0xD8, 0xFF}):
		return TypeJPEG
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return TypeGIF
	case len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return TypeWebP
	case isAVIF(b):
		return TypeAVIF
	}
	return ""
}

// CheckPicture checks b as a picture within lim and returns what it is and
// its bytes with Exif and XMP removed (a new slice; b is not changed). It
// refuses anything that is not one of the five formats by signature, bytes
// over the bound, a canvas or frame over the dimension bounds, more frames
// than the bound, and a structure it cannot walk.
func CheckPicture(b []byte, lim Limits) (Info, []byte, error) {
	if lim.MaxBytes <= 0 || int64(len(b)) > lim.MaxBytes {
		return Info{}, nil, fmt.Errorf("%w: %d bytes, at most %d", ErrTooLarge, len(b), lim.MaxBytes)
	}
	info := Info{MediaType: SniffPicture(b), Frames: 1}
	if info.MediaType == "" {
		return Info{}, nil, fmt.Errorf("%w: not a PNG, JPEG, GIF, WebP or AVIF picture", ErrTypeRefused)
	}
	var (
		out []byte
		err error
	)
	if info.MediaType == TypeAVIF {
		var a avifInfo
		a, out, err = walkAVIF(b)
		if err != nil {
			return Info{}, nil, err
		}
		info.Width, info.Height, info.Frames = a.width, a.height, a.frames
		if err := checkCanvas(info, lim); err != nil {
			return Info{}, nil, err
		}
		return info, out, nil
	}
	// The header alone gives the canvas, before any walk: a bomb's
	// dimensions are refused without reading further.
	cfg, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return Info{}, nil, malformed("%s header: %v", info.MediaType, err)
	}
	info.Width, info.Height = cfg.Width, cfg.Height
	if err := checkCanvas(info, lim); err != nil {
		return Info{}, nil, err
	}
	switch info.MediaType {
	case TypePNG:
		info.Frames, out, err = walkPNG(b)
	case TypeJPEG:
		out, err = stripJPEG(b)
	case TypeGIF:
		info.Frames, out, err = walkGIF(b, lim)
	case TypeWebP:
		info.Frames, out, err = walkWebP(b)
	}
	if err != nil {
		return Info{}, nil, err
	}
	if err := checkCanvas(info, lim); err != nil {
		return Info{}, nil, err
	}
	// The edit must leave a picture its header readers still take.
	if _, _, err := image.DecodeConfig(bytes.NewReader(out)); err != nil {
		return Info{}, nil, malformed("%s after stripping metadata: %v", info.MediaType, err)
	}
	return info, out, nil
}

func checkCanvas(info Info, lim Limits) error {
	if info.Width <= 0 || info.Height <= 0 {
		return malformed("no dimensions")
	}
	if info.Width > lim.MaxWidth || info.Height > lim.MaxHeight || int64(info.Width)*int64(info.Height) > lim.MaxPixels {
		return fmt.Errorf("%w: %dx%d, at most %dx%d and %d pixels", ErrDimensions,
			info.Width, info.Height, lim.MaxWidth, lim.MaxHeight, lim.MaxPixels)
	}
	if info.Frames > lim.MaxFrames {
		return fmt.Errorf("%w: %d frames, at most %d", ErrFrames, info.Frames, lim.MaxFrames)
	}
	return nil
}
