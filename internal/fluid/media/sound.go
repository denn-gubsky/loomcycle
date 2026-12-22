package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

// ---- MP3 ----

type mp3Header struct {
	size, samples, rate int64
}

var (
	mp3Bitrates1 = [16]int64{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320}
	mp3Bitrates2 = [16]int64{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160}
	mp3Rates     = [4]int64{44100, 48000, 32000, 0}
)

// mp3Frame reads the four-byte header of an MPEG layer III frame.
func mp3Frame(b []byte) (mp3Header, bool) {
	if len(b) < 4 || b[0] != 0xFF || b[1]&0xE0 != 0xE0 || b[1]>>1&3 != 1 {
		return mp3Header{}, false
	}
	version := b[1] >> 3 & 3 // 3 is MPEG-1, 2 MPEG-2, 0 MPEG-2.5
	rate, kbps := mp3Rates[b[2]>>2&3], mp3Bitrates1[b[2]>>4]
	h := mp3Header{samples: 1152}
	switch version {
	case 1:
		return h, false
	case 0, 2:
		h.samples, kbps, rate = 576, mp3Bitrates2[b[2]>>4], rate/2
		if version == 0 {
			rate /= 2
		}
	}
	if rate == 0 || kbps == 0 {
		return h, false
	}
	h.rate = rate
	h.size = h.samples/8*kbps*1000/rate + int64(b[2]>>1&1)
	return h, true
}

// walkMP3 steps over every frame, which gives the exact length, and empties
// the tags between them, ID3v2 (made one of padding), ID3v1 and APE, each
// left a valid tag of its own length: a player skips a tag, but reports
// zeros in its place as damaged sound. Bytes that are neither a
// frame, a tag nor zeros are refused: they could be anything.
func walkMP3(s *clip) error {
	var samples, rate int64
	for off := int64(0); off < s.size; {
		b, err := s.read(off, min(32, s.size-off))
		if err != nil {
			return err
		}
		if h, ok := mp3Frame(b); ok {
			if rate == 0 {
				rate = h.rate
			} else if rate != h.rate {
				return malformed("mp3: the sample rate changes")
			}
			samples += h.samples
			off += h.size // the last frame may be cut short
			continue
		}
		n := int64(0)
		switch {
		case bytes.HasPrefix(b, []byte("ID3")):
			if len(b) < 10 || (b[6]|b[7]|b[8]|b[9])&0x80 != 0 {
				return malformed("mp3: an ID3 tag")
			}
			n = 10 + (int64(b[6])<<21 | int64(b[7])<<14 | int64(b[8])<<7 | int64(b[9]))
			if b[5]&0x10 != 0 {
				n += 10 // a footer
			}
			if n > s.size-off || n-10 >= 1<<28 {
				return malformed("mp3: an ID3 tag past the end")
			}
			p := n - 10
			s.overwrite(off, n, []byte{'I', 'D', '3', 3, 0, 0, byte(p >> 21 & 0x7F), byte(p >> 14 & 0x7F), byte(p >> 7 & 0x7F), byte(p & 0x7F)})
		case bytes.HasPrefix(b, []byte("APETAGEX")) && len(b) == 32:
			// At a header, whose size counts the items and the footer; a tag
			// without a header starts with an item and is refused.
			if binary.LittleEndian.Uint32(b[20:])&(1<<29) == 0 {
				return malformed("mp3: an APE footer without its header")
			}
			n = 32 + int64(binary.LittleEndian.Uint32(b[12:]))
			if n < 64 || n > s.size-off {
				return malformed("mp3: an APE tag past the end")
			}
			// Emptied of its items, header and footer stay.
			clear(b[16:20])
			clear(b[24:])
			s.overwrite(off, n-32, b)
			foot := bytes.Clone(b)
			foot[23] &^= 1 << 5 // the flag that says "this is the header"
			s.overwrite(off+n-32, 32, foot)
		case bytes.HasPrefix(b, []byte("TAG+")) && s.size-off >= 227+128:
			n = 227
			s.overwrite(off, n, []byte("TAG+"))
		case bytes.HasPrefix(b, []byte("TAG")) && s.size-off >= 128:
			n = 128
			empty := make([]byte, n)
			copy(empty, "TAG")
			empty[n-1] = 0xFF // no genre
			s.overwrite(off, n, empty)
		default:
			for n < int64(len(b)) && b[n] == 0 {
				n++
			}
			if n == 0 {
				return malformed("mp3: bytes that are neither sound nor a tag, at %d", off)
			}
		}
		off += n
	}
	if samples == 0 {
		return malformed("mp3: no frames")
	}
	s.info.MediaType, s.info.AudioCodec = TypeMP3, "mp3"
	return s.setDuration(uint64(samples), uint64(rate))
}

// ---- Ogg Opus ----

// oggPage is one page: its header and payload in b, at file offset off.
type oggPage struct {
	off     int64
	b       []byte
	payload int // the offset of the payload in b
	// packetEnd is where the first packet ending in this page ends, in b; 0
	// when it goes on in the next.
	packetEnd int
}

const oggHeader = 27

func (s *clip) oggPageAt(off int64) (oggPage, error) {
	h, err := s.read(off, min(oggHeader+255, s.size-off))
	if err != nil {
		return oggPage{}, err
	}
	if len(h) < oggHeader || string(h[:4]) != "OggS" || h[4] != 0 || len(h) < oggHeader+int(h[26]) {
		return oggPage{}, malformed("ogg: no page at %d", off)
	}
	p := oggPage{off: off, payload: oggHeader + int(h[26])}
	n := p.payload
	for _, lace := range h[oggHeader:p.payload] {
		n += int(lace)
		if lace < 255 && p.packetEnd == 0 {
			p.packetEnd = n
		}
	}
	p.b, err = s.read(off, int64(n))
	return p, err
}

// walkOgg takes one Opus stream (RFC 7845). Its second packet, OpusTags, is
// rewritten as one with no vendor and no comments, padded with zeros, and the
// checksums of the pages it is on are made again.
func walkOgg(s *clip) error {
	first, err := s.oggPageAt(0)
	if err != nil {
		return err
	}
	head := first.b[first.payload:]
	if !bytes.HasPrefix(head, []byte("OpusHead")) || len(head) < 19 || first.packetEnd != len(first.b) {
		return fmt.Errorf("%w: an Ogg file that is not Opus alone", ErrTypeRefused)
	}
	serial, preSkip := string(first.b[14:18]), uint64(binary.LittleEndian.Uint16(head[10:]))
	off := int64(len(first.b))
	tags, started := false, false
	var last uint64
	for pages := 0; off < s.size; pages++ {
		p, err := s.oggPageAt(off)
		if err != nil {
			return err
		}
		if string(p.b[14:18]) != serial {
			return fmt.Errorf("%w: an Ogg file of several streams", ErrTypeRefused)
		}
		off += int64(len(p.b))
		if tags {
			if g := binary.LittleEndian.Uint64(p.b[6:]); g != 1<<64-1 {
				last = max(last, g)
			}
			continue
		}
		var fill []byte
		if !started {
			if !bytes.HasPrefix(p.b[p.payload:], []byte("OpusTags")) || len(p.b)-p.payload < 16 {
				return malformed("ogg: no OpusTags")
			}
			fill, started = []byte("OpusTags"), true
		}
		if p.packetEnd != 0 {
			if p.packetEnd != len(p.b) {
				return malformed("ogg: sound on the page of the tags")
			}
			tags = true
		}
		clear(p.b[p.payload:])
		copy(p.b[p.payload:], fill)
		clear(p.b[22:26])
		binary.LittleEndian.PutUint32(p.b[22:], oggCRC(p.b))
		s.overwrite(p.off, int64(len(p.b)), p.b)
		if pages > 1024 { // 64 MiB of tags
			return malformed("ogg: tags without end")
		}
	}
	if !tags {
		return malformed("ogg: no OpusTags")
	}
	s.info.MediaType, s.info.AudioCodec = TypeOgg, "opus"
	return s.setDuration(max(last, preSkip)-preSkip, 48000)
}

var oggTable = func() (t [256]uint32) {
	for i := range t {
		r := uint32(i) << 24
		for range 8 {
			if r&(1<<31) != 0 {
				r = r<<1 ^ 0x04C11DB7
			} else {
				r <<= 1
			}
		}
		t[i] = r
	}
	return t
}()

func oggCRC(b []byte) uint32 {
	var r uint32
	for _, c := range b {
		r = r<<8 ^ oggTable[byte(r>>24)^c]
	}
	return r
}

// ---- WAV ----

func walkWAV(s *clip) error {
	var format, data bool
	var perSecond, sound uint64
	for off, n := int64(12), 0; off < s.size; n++ {
		if n == maxClipElements {
			return malformed("too many chunks")
		}
		if s.size-off < 8 {
			s.overwrite(off, s.size-off, nil)
			break
		}
		h, err := s.read(off, 8)
		if err != nil {
			return err
		}
		id, size := string(h[:4]), int64(binary.LittleEndian.Uint32(h[4:]))
		if size > s.size-off-8 {
			return malformed("wav: a %q chunk of %d bytes past the end of the file", id, size)
		}
		switch id {
		case "fmt ":
			if format {
				return malformed("wav: a second fmt chunk")
			}
			format = true
			if perSecond, err = s.wavFormat(off+8, size); err != nil {
				return err
			}
		case "data":
			if data {
				return malformed("wav: a second data chunk")
			}
			data, sound = true, uint64(size)
		case "fact":
		default: // LIST, bext, iXML, id3 and anything unknown
			s.overwrite(off, 4, []byte("JUNK"))
			s.overwrite(off+8, size, nil)
		}
		off += 8 + size + size&1
	}
	if !format || !data {
		return malformed("wav: no fmt or data chunk")
	}
	s.info.MediaType, s.info.AudioCodec = TypeWAV, "pcm"
	return s.setDuration(sound, perSecond)
}

// wavFormat checks a fmt chunk (PCM or float samples) and returns the bytes a
// second of it takes.
func (s *clip) wavFormat(off, size int64) (uint64, error) {
	if size < 16 {
		return 0, malformed("wav: a short fmt chunk")
	}
	b, err := s.read(off, min(size, 40))
	if err != nil {
		return 0, err
	}
	tag := binary.LittleEndian.Uint16(b)
	if tag == 0xFFFE { // extensible: the real tag opens the sub-format
		if len(b) < 40 {
			return 0, malformed("wav: a short fmt chunk")
		}
		tag = binary.LittleEndian.Uint16(b[24:])
	}
	if tag != 1 && tag != 3 {
		return 0, codecRefused(fmt.Sprintf("wav format %d", tag), "PCM")
	}
	rate, per, align := uint64(binary.LittleEndian.Uint32(b[4:])), uint64(binary.LittleEndian.Uint32(b[8:])), uint64(binary.LittleEndian.Uint16(b[12:]))
	if per == 0 || per != rate*align {
		return 0, malformed("wav: %d bytes a second for %d samples of %d bytes", per, rate, align)
	}
	return per, nil
}
