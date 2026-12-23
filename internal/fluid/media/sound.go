package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

// CheckSound is CheckClip for a sound held in memory: it returns a copy of b
// with the metadata removed. A file with a video track is refused.
func CheckSound(b []byte, maxBytes int64) (ClipInfo, []byte, error) {
	f := soundBytes(bytes.Clone(b))
	info, err := CheckClip(f, int64(len(f)), ClipLimits{MaxAudioBytes: maxBytes})
	if err != nil {
		return ClipInfo{}, nil, err
	}
	return info, f, nil
}

// soundBytes is a ClipFile in memory. CheckClip writes only within it.
type soundBytes []byte

func (s soundBytes) ReadAt(p []byte, off int64) (int, error) {
	return bytes.NewReader(s).ReadAt(p, off)
}

func (s soundBytes) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(p)) > int64(len(s)) {
		return 0, io.ErrShortWrite
	}
	return copy(s[off:], p), nil
}

// ---- MP3 ----

// maxMP3Tags bounds the tags and runs of zeros between a file's frames.
const maxMP3Tags = 10_000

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
	tags := 0
	end, err := s.mp3Tail()
	if err != nil {
		return err
	}
	for off := int64(0); off < end; {
		b, err := s.read(off, min(32, end-off))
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
		if tags++; tags > maxMP3Tags {
			return malformed("mp3: too many tags")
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
			if n > end-off || n-10 >= 1<<28 {
				return malformed("mp3: an ID3 tag past the end")
			}
			p := n - 10
			s.overwrite(off, n, []byte{'I', 'D', '3', 3, 0, 0, byte(p >> 21 & 0x7F), byte(p >> 14 & 0x7F), byte(p >> 7 & 0x7F), byte(p & 0x7F)})
		case bytes.HasPrefix(b, []byte("APETAGEX")) && len(b) == 32:
			// At a header, whose size counts the items and the footer.
			if binary.LittleEndian.Uint32(b[20:])&(1<<29) == 0 {
				return malformed("mp3: an APE footer without its header")
			}
			n = 32 + int64(binary.LittleEndian.Uint32(b[12:]))
			if n < 64 || n > end-off {
				return malformed("mp3: an APE tag past the end")
			}
			s.emptyAPE(off, n, b)
		case bytes.HasPrefix(b, []byte("TAG")) && end-off >= 128:
			n = 128
			s.emptyID3v1(off)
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

// mp3Tail empties the tags at the end of the file and returns where they
// begin. They are found from the end: a last frame cut short would, by its
// length, reach into them.
func (s *clip) mp3Tail() (int64, error) {
	end := s.size
	for range 8 {
		at := func(back int64, sig string) ([]byte, error) {
			if end < back {
				return nil, nil
			}
			b, err := s.read(end-back, min(back, 32))
			if err != nil || !bytes.HasPrefix(b, []byte(sig)) {
				return nil, err
			}
			return b, nil
		}
		if b, err := at(128, "TAG"); err != nil {
			return 0, err
		} else if b != nil {
			end -= 128
			s.emptyID3v1(end)
			if b, err := at(227, "TAG+"); err != nil {
				return 0, err
			} else if b != nil {
				end -= 227
				s.overwrite(end, 227, []byte("TAG+"))
			}
			continue
		}
		b, err := at(32, "APETAGEX")
		if err != nil {
			return 0, err
		}
		if b == nil {
			return end, nil
		}
		// A footer's size counts the items and itself, not a header.
		n, header := int64(binary.LittleEndian.Uint32(b[12:])), b[23]&0x80 != 0
		if header {
			n += 32
		}
		if n < 32 || header && n < 64 || n > end {
			return 0, malformed("mp3: an APE tag past the start")
		}
		end -= n
		if header {
			s.emptyAPE(end, n, b)
			continue
		}
		s.overwrite(end, n-32, nil)
		clear(b[16:20])
		clear(b[24:])
		s.overwrite(end+n-32, 32, b)
	}
	return 0, malformed("mp3: too many tags")
}

func (s *clip) emptyID3v1(off int64) {
	empty := make([]byte, 128)
	copy(empty, "TAG")
	empty[127] = 0xFF // no genre
	s.overwrite(off, 128, empty)
}

// emptyAPE empties the APE tag of n bytes at off of its items; its header
// and footer, one of which is b, stay.
func (s *clip) emptyAPE(off, n int64, b []byte) {
	const isHeader = 1 << 5
	head := bytes.Clone(b)
	clear(head[16:20]) // the count
	clear(head[24:])
	foot := bytes.Clone(head)
	head[23] |= isHeader
	foot[23] &^= isHeader
	s.overwrite(off, n-32, head)
	s.overwrite(off+n-32, 32, foot)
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

const (
	oggHeader = 27
	// Header flags: the page begins inside a packet, is the first of its
	// stream, is the last.
	oggContinued = 0x01
	oggFirst     = 0x02
	oggLast      = 0x04
)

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

// opusSamples is how many samples of 48 kHz the packets that begin on the page
// decode to, and whether its last one goes on in the next page; open says that
// the page before ended so.
func (p oggPage) opusSamples(open bool) (n uint64, goesOn bool) {
	begins := !open || p.b[5]&oggContinued == 0
	at := p.payload
	for _, lace := range p.b[oggHeader:p.payload] {
		if begins {
			n += opusPacketSamples(p.b[at : at+int(lace)])
		}
		at += int(lace)
		begins = lace < 255
	}
	return n, p.payload > oggHeader && !begins || p.payload == oggHeader && open
}

// opusPacketSamples is how long the packet beginning with b plays, by its
// first bytes (RFC 6716 §3.1): the length of a frame, and how many.
func opusPacketSamples(b []byte) uint64 {
	const longest = 5760 // 120 ms
	if len(b) == 0 {
		return longest
	}
	var frame uint64
	switch config := b[0] >> 3; {
	case config < 12:
		frame = [...]uint64{480, 960, 1920, 2880}[config&3]
	case config < 16:
		frame = [...]uint64{480, 960}[config&1]
	default:
		frame = 120 << (config & 3)
	}
	switch b[0] & 3 {
	case 0:
		return frame
	case 1, 2:
		return 2 * frame
	}
	if len(b) < 2 {
		return longest
	}
	return min(frame*uint64(b[1]&63), longest)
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
	tags, started, ended := false, false, false
	var last, decoded uint64
	open := false // a packet goes on in the next page
	for pages := 0; off < s.size; pages++ {
		p, err := s.oggPageAt(off)
		if err != nil {
			return err
		}
		if string(p.b[14:18]) != serial {
			return fmt.Errorf("%w: an Ogg file of several streams", ErrTypeRefused)
		}
		// A second stream after the first, which may bear the same number,
		// would bring tags of its own.
		if ended || p.b[5]&oggFirst != 0 {
			return fmt.Errorf("%w: an Ogg file of several streams", ErrTypeRefused)
		}
		ended = p.b[5]&oggLast != 0
		off += int64(len(p.b))
		// A reader that checks a page's sum skips a damaged one and looks for
		// the next inside it, where whole pages may lie uncounted.
		if s.whole {
			b := bytes.Clone(p.b)
			clear(b[22:26])
			if oggCRC(b) != binary.LittleEndian.Uint32(p.b[22:]) {
				return malformed("ogg: a damaged page at %d", p.off)
			}
		}
		if tags {
			if g := binary.LittleEndian.Uint64(p.b[6:]); g != 1<<64-1 {
				last = max(last, g)
			}
			var n uint64
			n, open = p.opusSamples(open)
			decoded += n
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
	s.decodedMS = int64(decoded / 48)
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
		if id == "data" && size == 1<<32-1 {
			return malformed("wav: written to a pipe, without its length; write it again (ffmpeg -i IN -c copy OUT.wav)")
		}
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
			s.overwrite(off+8+40, size-40, nil)
		case "data":
			if data {
				return malformed("wav: a second data chunk")
			}
			data, sound = true, uint64(size)
		case "fact":
			s.overwrite(off+8+4, size-4, nil) // a count of samples
		default: // LIST, bext, iXML, id3 and anything unknown
			s.overwrite(off, 4, []byte("JUNK"))
			s.overwrite(off+8, size, nil)
		}
		off += 8 + size
		if size&1 == 1 && off < s.size {
			s.overwrite(off, 1, nil) // a pad
			off++
		}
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
	channels, sampleBits := uint64(binary.LittleEndian.Uint16(b[2:])), uint64(binary.LittleEndian.Uint16(b[14:]))
	if per == 0 || per != rate*align || align != channels*((sampleBits+7)/8) {
		return 0, malformed("wav: %d bytes a second for %d samples of %d channels of %d bits", per, rate, channels, sampleBits)
	}
	return per, nil
}
