package config

import (
	"reflect"
	"strings"
	"testing"
)

// transcriptionBase declares what the transcription block may point at: an
// OpenAI-protocol provider serving a whisper model, and one alias of each kind.
const transcriptionBase = `
defaults: { provider: anthropic, model: x }
providers:
  whisper-local: { driver: openai, base_url: "http://whisper:8000/v1" }
models:
  whisper: { provider: whisper-local, model: large-v3, kind: transcriber }
  whisper-free: { model: large-v3, kind: transcriber }
  whisper-pattern: { provider: whisper-local, model_pattern: "large-*", kind: transcriber }
  whisper-elsewhere: { provider: openai, model: whisper-1, kind: transcriber }
  talker: { provider: anthropic, model: claude-x, kind: chat }
  plain: { provider: anthropic, model: claude-y }
  embed: { provider: openai, model: text-embedding-3-small, kind: embedder }
`

// TestTranscriptionConfig_DefaultsAppliedAtLoad — every unset field comes back
// at its documented default, and the values written stay as written.
func TestTranscriptionConfig_DefaultsAppliedAtLoad(t *testing.T) {
	cfg := mustLoadOn(t, transcriptionBase, `
transcription:
  ocr: { engine: vision }
  stt: { engine: openai-audio, provider: whisper-local, model: whisper }
`)
	wantOCR := OCRConfig{
		Engine: "vision", Tier: "middle", Language: "uk+ru",
		MaxPagesPerCall: 100, MaxPagesPerRun: 300, OCRMinCharsPerPage: 40, MaxTokensPerPage: 2000,
	}
	if cfg.Transcription.OCR == nil || !reflect.DeepEqual(*cfg.Transcription.OCR, wantOCR) {
		t.Errorf("ocr = %+v, want %+v", cfg.Transcription.OCR, wantOCR)
	}
	wantSTT := STTConfig{
		Engine: "openai-audio", Provider: "whisper-local", Model: "whisper", Language: "uk", Diarize: "auto",
		MaxMinutesPerCall: 120, MaxMinutesPerRun: 300, ChunkMinutes: 10, ChunkOverlapSeconds: 2, TimeoutSeconds: 1800,
	}
	if cfg.Transcription.STT == nil || !reflect.DeepEqual(*cfg.Transcription.STT, wantSTT) {
		t.Errorf("stt = %+v, want %+v", cfg.Transcription.STT, wantSTT)
	}
	if !cfg.Transcription.OCREnabled() || !cfg.Transcription.STTEnabled() {
		t.Error("both engines are configured, want both enabled")
	}
}

// TestTranscriptionConfig_ResolvedIsIdempotent — the one place defaults are
// applied can be called again on its own output without changing it, so a
// caller that resolves a loaded (already resolved) block gets the same block.
func TestTranscriptionConfig_ResolvedIsIdempotent(t *testing.T) {
	in := TranscriptionConfig{OCR: &OCRConfig{Engine: "vision"}, STT: &STTConfig{Engine: "off"}}
	once := in.Resolved()
	twice := once.Resolved()
	if !reflect.DeepEqual(once, twice) {
		t.Errorf("Resolved twice = %+v / %+v, want equal", *twice.OCR, *twice.STT)
	}
	if in.OCR.Tier != "" {
		t.Error("Resolved wrote into its input; it must return a copy")
	}
}

// TestTranscriptionConfig_LowerPerRunCapLowersDefaultPerCall — an operator who
// writes only a per-run cap below the per-call default is not refused for a
// value they never wrote: the per-call default follows the per-run cap down.
func TestTranscriptionConfig_LowerPerRunCapLowersDefaultPerCall(t *testing.T) {
	cfg := mustLoadOn(t, transcriptionBase, `
transcription:
  ocr: { engine: vision, max_pages_per_run: 50 }
  stt: { engine: off, max_minutes_per_run: 60, max_minutes_per_call: 5 }
`)
	if got := cfg.Transcription.OCR.MaxPagesPerCall; got != 50 {
		t.Errorf("max_pages_per_call = %d, want 50 (the per-run cap)", got)
	}
	if got := cfg.Transcription.STT.ChunkMinutes; got != 5 {
		t.Errorf("chunk_minutes = %d, want 5 (the per-call cap)", got)
	}
}

// TestTranscriptionConfig_RefusesBadValues — each field's refusal, naming the
// place, so `loomcycle validate` points at the line to fix.
func TestTranscriptionConfig_RefusesBadValues(t *testing.T) {
	refuseEach(t, transcriptionBase+"transcription:\n  ", []refusal{
		// ocr
		{"ocr engine missing", "ocr: { tier: middle }", says{"transcription.ocr.engine is required", "vision", "off"}},
		{"ocr engine unknown", "ocr: { engine: tesseract }", says{"transcription.ocr.engine", `"tesseract"`}},
		{"ocr command engine", "ocr: { engine: command }", says{"transcription.ocr.engine", `"command"`, "not available yet"}},
		{"ocr http engine", "ocr: { engine: http }", says{"transcription.ocr.engine", `"http"`, "not available yet"}},
		{"ocr command block", "ocr: { engine: vision, command: { template: x } }", says{"transcription.ocr.command", "not available yet"}},
		{"ocr http block", "ocr: { engine: vision, http: { url: x } }", says{"transcription.ocr.http", "not available yet"}},
		{"ocr unknown key", "ocr: { engine: vision, max_page_per_run: 3 }", says{"transcription.ocr", `unknown key "max_page_per_run"`}},
		{"ocr bad tier", "ocr: { engine: vision, tier: huge }", says{"transcription.ocr.tier", `"huge"`}},
		{"ocr model not an alias", "ocr: { engine: vision, model: gpt-x }", says{"transcription.ocr.model", `"gpt-x" is not a models: alias`}},
		{"ocr model a transcriber", "ocr: { engine: vision, model: whisper }", says{"transcription.ocr.model", "kind: transcriber", "kind: chat is needed"}},
		{"ocr model an embedder", "ocr: { engine: vision, model: embed }", says{"transcription.ocr.model", "kind: embedder"}},
		{"ocr bad language", "ocr: { engine: vision, language: klingon }", says{"transcription.ocr.language", `"klingon"`}},
		{"ocr negative per call", "ocr: { engine: vision, max_pages_per_call: -1 }", says{"transcription.ocr.max_pages_per_call", ">= 0"}},
		{"ocr negative per run", "ocr: { engine: vision, max_pages_per_run: -1 }", says{"transcription.ocr.max_pages_per_run"}},
		{"ocr negative min chars", "ocr: { engine: vision, ocr_min_chars_per_page: -1 }", says{"transcription.ocr.ocr_min_chars_per_page"}},
		{"ocr negative tokens", "ocr: { engine: vision, max_tokens_per_page: -1 }", says{"transcription.ocr.max_tokens_per_page"}},
		{"ocr per call above per run", "ocr: { engine: vision, max_pages_per_call: 20, max_pages_per_run: 10 }", says{"max_pages_per_call (20)", "max_pages_per_run (10)"}},
		{"ocr rasterize empty", "ocr: { engine: vision, rasterize: { command: \"  \" } }", says{"transcription.ocr.rasterize.command", "required"}},
		{"ocr rasterize without in", "ocr: { engine: vision, rasterize: { command: \"pdftoppm x\" } }", says{"transcription.ocr.rasterize.command", "{in}"}},
		{"ocr rasterize unknown key", "ocr: { engine: vision, rasterize: { cmd: x } }", says{"transcription.ocr.rasterize", `unknown key "cmd"`}},
		{"ocr blank prompt template", "ocr: { engine: vision, prompt_template: \"   \" }", says{"transcription.ocr.prompt_template", "blank"}},
		// stt
		{"stt engine missing", "stt: { provider: whisper-local }", says{"transcription.stt.engine is required", "openai-audio", "off"}},
		{"stt engine unknown", "stt: { engine: deepgram }", says{"transcription.stt.engine", `"deepgram"`}},
		{"stt gemini engine", "stt: { engine: gemini-audio }", says{"transcription.stt.engine", `"gemini-audio"`, "not available yet"}},
		{"stt command engine", "stt: { engine: command }", says{"transcription.stt.engine", `"command"`, "not available yet"}},
		{"stt http engine", "stt: { engine: http }", says{"transcription.stt.engine", `"http"`, "not available yet"}},
		{"stt command block", "stt: { engine: off, command: { template: x } }", says{"transcription.stt.command", "not available yet"}},
		{"stt unknown key", "stt: { engine: off, chunk_minute: 3 }", says{"transcription.stt", `unknown key "chunk_minute"`}},
		{"stt provider missing", "stt: { engine: openai-audio, model: whisper }", says{"transcription.stt.provider is required"}},
		{"stt provider unknown", "stt: { engine: openai-audio, provider: nowhere, model: whisper }", says{"transcription.stt.provider", `"nowhere"`}},
		{"stt provider not openai protocol", "stt: { engine: openai-audio, provider: anthropic, model: whisper-free }", says{"transcription.stt.provider", `"anthropic"`, "openai"}},
		{"stt model missing", "stt: { engine: openai-audio, provider: whisper-local }", says{"transcription.stt.model is required"}},
		{"stt model not an alias", "stt: { engine: openai-audio, provider: whisper-local, model: large-v3 }", says{"transcription.stt.model", `"large-v3" is not a models: alias`}},
		{"stt model a chat alias", "stt: { engine: openai-audio, provider: whisper-local, model: talker }", says{"transcription.stt.model", "kind: chat", "kind: transcriber is needed"}},
		{"stt model an untagged alias", "stt: { engine: openai-audio, provider: whisper-local, model: plain }", says{"transcription.stt.model", "kind: transcriber"}},
		{"stt model on another provider", "stt: { engine: openai-audio, provider: whisper-local, model: whisper-elsewhere }", says{"transcription.stt.model", `"openai"`, `"whisper-local"`}},
		{"stt bad language", "stt: { engine: off, language: xx }", says{"transcription.stt.language", `"xx"`}},
		{"stt combined language", "stt: { engine: off, language: uk+ru }", says{"transcription.stt.language", "one language"}},
		{"stt vocabulary too long", "stt: { engine: off, vocabulary: \"" + strings.Repeat("a", MaxTranscriptionVocabularyRunes+1) + "\" }", says{"transcription.stt.vocabulary", "longer than"}},
		{"stt empty languages", "stt: { engine: off, languages: [] }", says{"transcription.stt.languages is empty"}},
		{"stt bad listed language", "stt: { engine: off, languages: [uk, xx] }", says{"transcription.stt.languages[1]", `"xx"`}},
		{"stt combined listed language", "stt: { engine: off, languages: [uk+ru] }", says{"transcription.stt.languages[0]", "one language"}},
		{"stt language listed twice", "stt: { engine: off, languages: [uk, UK] }", says{"transcription.stt.languages", `"uk" is listed twice`}},
		{"stt default off the list", "stt: { engine: off, language: de, languages: [uk, en] }", says{"transcription.stt.language", `"de"`, "uk, en"}},
		{"stt empty accepts", "stt: { engine: off, accepts: [] }", says{"transcription.stt.accepts is empty"}},
		{"stt unknown accepted type", "stt: { engine: off, accepts: [audio/wav, audio/aiff] }", says{"transcription.stt.accepts[1]", `"audio/aiff"`, "audio/webm"}},
		{"stt bad diarize", "stt: { engine: off, diarize: maybe }", says{"transcription.stt.diarize", `"maybe"`}},
		{"stt negative per call", "stt: { engine: off, max_minutes_per_call: -1 }", says{"transcription.stt.max_minutes_per_call"}},
		{"stt negative per run", "stt: { engine: off, max_minutes_per_run: -1 }", says{"transcription.stt.max_minutes_per_run"}},
		{"stt negative chunk", "stt: { engine: off, chunk_minutes: -1 }", says{"transcription.stt.chunk_minutes"}},
		{"stt negative overlap", "stt: { engine: off, chunk_overlap_seconds: -1 }", says{"transcription.stt.chunk_overlap_seconds"}},
		{"stt per call above per run", "stt: { engine: off, max_minutes_per_call: 90, max_minutes_per_run: 60 }", says{"max_minutes_per_call (90)", "max_minutes_per_run (60)"}},
		{"stt chunk above per call", "stt: { engine: off, chunk_minutes: 30, max_minutes_per_call: 20 }", says{"chunk_minutes (30)", "max_minutes_per_call (20)"}},
		{"stt overlap not under chunk", "stt: { engine: off, chunk_minutes: 1, chunk_overlap_seconds: 60 }", says{"chunk_overlap_seconds (60)", "chunk_minutes"}},
		{"stt media without in", "stt: { engine: off, media: { command: \"ffmpeg -f wav {out}\" } }", says{"transcription.stt.media.command", "{in}"}},
		{"stt media without out", "stt: { engine: off, media: { command: \"ffmpeg -i {in} -f wav out.wav\" } }", says{"transcription.stt.media.command", "{out}"}},
		{"stt negative timeout", "stt: { engine: off, timeout_s: -1 }", says{"transcription.stt.timeout_s"}},
		{"stt model a pattern alias", "stt: { engine: openai-audio, provider: whisper-local, model: whisper-pattern }", says{"transcription.stt.model", "must name its model"}},
		// block
		{"unknown sub-block", "tts: { engine: off }", says{"transcription", `unknown key "tts"`}},
	})
}

// TestTranscriptionConfig_DjVuHelpersAreCheckedAtLoad: a DjVu helper is
// refused at load the way the runner would refuse it (RFC GV P3): a key the
// block does not take, a command the runner cannot parse, a placeholder its
// job does not fill or one it needs and lacks, inspect without text, and
// a page rasterizer (RFC GV P4) missing a placeholder its job fills or
// naming one it does not.
func TestTranscriptionConfig_DjVuHelpersAreCheckedAtLoad(t *testing.T) {
	const text = `text: { command: "djvutxt --detail=page --page={pages} {in}" }`
	refuseEach(t, transcriptionBase+"transcription:\n  ocr:\n    engine: off\n    djvu: ", []refusal{
		{"unknown key", "{ txt: { command: x } }", says{"transcription.ocr.djvu", `unknown key "txt"`}},
		{"unknown helper key", "{ text: { cmd: x } }", says{"transcription.ocr.djvu.text", `unknown key "cmd"`}},
		{"rasterize unknown key", "{ " + text + ", rasterize: { cmd: x } }", says{"transcription.ocr.djvu.rasterize", `unknown key "cmd"`}},
		{"rasterize without page", "{ " + text + ", rasterize: { command: \"ddjvu -format=tiff -size={size} {in} {out}\" } }", says{"transcription.ocr.djvu.rasterize.command", "{page}"}},
		{"rasterize without size", "{ " + text + ", rasterize: { command: \"ddjvu -format=tiff -page={page} {in} {out}\" } }", says{"transcription.ocr.djvu.rasterize.command", "{size}"}},
		{"rasterize without out", "{ " + text + ", rasterize: { command: \"ddjvu -format=tiff -page={page} -size={size} {in}\" } }", says{"transcription.ocr.djvu.rasterize.command", "{out}"}},
		{"rasterize pages", "{ " + text + ", rasterize: { command: \"ddjvu -page={pages} -size={size} {in} {out}\" } }", says{"transcription.ocr.djvu.rasterize.command", "unknown placeholder {pages}"}},
		{"rasterize shell syntax", "{ " + text + ", rasterize: { command: \"ddjvu -page={page} -size={size} {in} {out} > /tmp/x\" } }", says{"transcription.ocr.djvu.rasterize.command"}},
		{"no text", "{ inspect: { command: \"djvused -e {script} {in}\" } }", says{"transcription.ocr.djvu.text is required"}},
		{"text empty", "{ text: { command: \"  \" } }", says{"transcription.ocr.djvu.text.command is required"}},
		{"text without pages", "{ text: { command: \"djvutxt --detail=page {in}\" } }", says{"transcription.ocr.djvu.text.command", "{pages}"}},
		{"text without in", "{ text: { command: \"djvutxt --page={pages} book.djvu\" } }", says{"transcription.ocr.djvu.text.command", "{in}"}},
		{"text unknown placeholder", "{ text: { command: \"djvutxt --page={pages} {in} {out}\" } }", says{"transcription.ocr.djvu.text.command", "unknown placeholder {out}"}},
		{"text shell syntax", "{ text: { command: \"djvutxt --page={pages} {in} | head\" } }", says{"transcription.ocr.djvu.text.command"}},
		{"text program a placeholder", "{ text: { command: \"{in} --page={pages}\" } }", says{"transcription.ocr.djvu.text.command", "program"}},
		{"inspect without script", "{ " + text + ", inspect: { command: \"djvused -e print-meta {in}\" } }", says{"transcription.ocr.djvu.inspect.command", "{script}"}},
		{"inspect pages", "{ " + text + ", inspect: { command: \"djvused -e {script} {in} {pages}\" } }", says{"transcription.ocr.djvu.inspect.command", "unknown placeholder {pages}"}},
	})

	cfg := mustLoadOn(t, transcriptionBase, `
transcription:
  ocr:
    engine: off
    djvu:
      text: { command: "djvutxt --detail=page --page={pages} {in}" }
      inspect: { command: "djvused -e {script} {in}" }
      rasterize: { command: "ddjvu -format=tiff -page={page} -size={size} {in} {out}" }
`)
	d := cfg.Transcription.OCR.DjVu
	if d == nil || d.Text == nil || d.Inspect == nil || d.Inspect.Command != "djvused -e {script} {in}" {
		t.Fatalf("djvu = %+v", d)
	}
	if d.Rasterize == nil || d.Rasterize.Command != "ddjvu -format=tiff -page={page} -size={size} {in} {out}" {
		t.Fatalf("rasterize = %+v", d.Rasterize)
	}
	if again := cfg.Transcription.Resolved().OCR.DjVu; again == d || again.Text == d.Text || again.Rasterize == d.Rasterize {
		t.Error("Resolved shares the DjVu helpers with the stored config")
	}
}

// TestTranscriptionConfig_AcceptsGoodValues — the values the refusals above sit
// next to load, normalised where the field has a canonical form.
func TestTranscriptionConfig_AcceptsGoodValues(t *testing.T) {
	cfg := mustLoadOn(t, transcriptionBase, `
transcription:
  ocr:
    engine: vision
    tier: high
    model: talker
    language: " UK+En "
    max_pages_per_call: 10
    max_pages_per_run: 20
    ocr_min_chars_per_page: 5
    max_tokens_per_page: 500
    rasterize: { command: "pdftoppm -r 150 -png {in} {out_prefix}" }
    prompt_template: "Transcribe."
  stt:
    engine: openai-audio
    provider: whisper-local
    model: whisper-free
    language: EN
    vocabulary: "Kyiv\nOblenergo"
    diarize: off
    max_minutes_per_call: 30
    max_minutes_per_run: 60
    chunk_minutes: 5
    chunk_overlap_seconds: 3
    media: { command: "ffmpeg -i {in} -ac 1 -ar 16000 -f wav {out}" }
`)
	if got := cfg.Transcription.OCR.Language; got != "uk+en" {
		t.Errorf("ocr.language = %q, want uk+en", got)
	}
	if got := cfg.Transcription.STT.Language; got != "en" {
		t.Errorf("stt.language = %q, want en", got)
	}
	if got := cfg.Transcription.STT.Vocabulary; got != "Kyiv Oblenergo" {
		t.Errorf("stt.vocabulary = %q, want the newline folded to a space", got)
	}
	if got := cfg.Transcription.OCR.Rasterize.Command; !strings.Contains(got, "{in}") {
		t.Errorf("rasterize.command = %q, want it stored as written", got)
	}
	if !cfg.Transcription.OCREnabled() || !cfg.Transcription.STTEnabled() {
		t.Error("both engines configured, want both enabled")
	}

	// Both engines are off with engine: off, and without the block: the state
	// of a deployment that never heard of it.
	for _, off := range []string{"", "transcription:\n  ocr: { engine: off }\n  stt: { engine: off }\n"} {
		if tr := mustLoadOn(t, transcriptionBase, off).Transcription; tr.OCREnabled() || tr.STTEnabled() {
			t.Errorf("%q: transcription = %+v, want both engines off", off, tr)
		}
	}
}

// TestTranscriptionConfig_STTListsAreNormalised — languages and accepts are
// lower-cased and trimmed. Without a language the first listed one is the
// default; without a list any supported code is allowed, and accepts stays nil
// (the engine's own list).
func TestTranscriptionConfig_STTListsAreNormalised(t *testing.T) {
	for _, c := range []struct {
		name, keys, language string
		languages, accepts   []string
		allows, refuses      string
	}{
		{"no lists", "", "uk", nil, nil, "de", ""},
		{"the first listed language is the default", `, languages: [" RU ", uk, en]`, "ru", []string{"ru", "uk", "en"}, nil, "en", "de"},
		{"a written default wins", ", language: en, languages: [uk, en]", "en", []string{"uk", "en"}, nil, "uk", "de"},
		{"accepts", `, accepts: [" Audio/WAV ", video/webm]`, "uk", nil, []string{"audio/wav", "video/webm"}, "de", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := mustLoadOn(t, transcriptionBase, "transcription:\n  stt: { engine: off"+c.keys+" }\n").Transcription.STT
			if s.Language != c.language || !reflect.DeepEqual(s.Languages, c.languages) || !reflect.DeepEqual(s.Accepts, c.accepts) {
				t.Errorf("language %q, languages %v, accepts %v; want %q, %v, %v", s.Language, s.Languages, s.Accepts, c.language, c.languages, c.accepts)
			}
			if !s.AllowsLanguage(c.allows) || (c.languages != nil && s.AllowsLanguage(c.refuses)) {
				t.Errorf("want %q allowed, and %q refused when there is a list", c.allows, c.refuses)
			}
		})
	}
}

// --- sanitisers that config owns (the transcribe package wraps them) ---

func TestNormalizeTranscriptionLanguage(t *testing.T) {
	for _, c := range []struct {
		in    string
		combo bool
		want  string
		ok    bool
	}{
		{"uk", false, "uk", true},
		{" RU ", false, "ru", true},
		{"uk+ru", true, "uk+ru", true},
		{"uk+ru", false, "", false},
		{"uk+uk", true, "", false},
		{"uk+ru+en+de", true, "", false},
		{"uk+", true, "", false},
		{"", false, "", false},
		{"xx", false, "", false},
		{"uk;rm -rf", true, "", false},
		{"uk\nru", true, "", false},
	} {
		got, err := NormalizeTranscriptionLanguage(c.in, c.combo)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("NormalizeTranscriptionLanguage(%q, %v) = (%q, %v), want (%q, ok=%v)", c.in, c.combo, got, err, c.want, c.ok)
		}
	}
}

func TestSanitizeTranscriptionVocabulary(t *testing.T) {
	for _, c := range []struct {
		in, want string
		ok       bool
	}{
		{"Kyiv, Oblenergo", "Kyiv, Oblenergo", true},
		{"a\nb\r\nc\td", "a b c d", true},
		{"  spaced   out  ", "spaced out", true},
		{"bell\x07char", "bellchar", true},
		{"rtl\u202eoverride\u200bzw", "rtloverridezw", true},
		{"\x00\x1b[31m", "[31m", true},
		{"", "", true},
		{strings.Repeat("я", MaxTranscriptionVocabularyRunes), strings.Repeat("я", MaxTranscriptionVocabularyRunes), true},
		{strings.Repeat("я", MaxTranscriptionVocabularyRunes+1), "", false},
		{"bad\xffutf8", "", false},
	} {
		got, err := SanitizeTranscriptionVocabulary(c.in)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("SanitizeTranscriptionVocabulary(%q) = (%q, %v), want (%q, ok=%v)", c.in, got, err, c.want, c.ok)
		}
	}
}

// TestStampHelperWrapper_ReachesEveryHelperCommandField is a census over the
// Config type: every HelperCommand reachable from it, through any chain of
// struct and pointer fields, is allocated and must come back stamped with
// LOOMCYCLE_HELPER_WRAPPER. A helper field added anywhere without a line in
// stampHelperWrapper would run unconfined; this fails instead.
func TestStampHelperWrapper_ReachesEveryHelperCommandField(t *testing.T) {
	helperT := reflect.TypeOf(HelperCommand{})
	memo := map[reflect.Type]bool{}
	var holds func(reflect.Type) bool
	holds = func(rt reflect.Type) bool {
		for rt.Kind() == reflect.Pointer {
			rt = rt.Elem()
		}
		if rt == helperT {
			return true
		}
		if v, ok := memo[rt]; ok {
			return v
		}
		memo[rt] = false // a cycle back here adds nothing
		found := false
		switch rt.Kind() {
		case reflect.Struct:
			for i := 0; i < rt.NumField(); i++ {
				if rt.Field(i).IsExported() && holds(rt.Field(i).Type) {
					found = true
				}
			}
		case reflect.Map, reflect.Slice, reflect.Array:
			found = holds(rt.Elem())
		}
		memo[rt] = found
		return found
	}
	// fill allocates every pointer on a path to a HelperCommand and returns
	// the HelperCommands it made, by field path.
	var fill func(v reflect.Value, path string, out map[string]*HelperCommand)
	fill = func(v reflect.Value, path string, out map[string]*HelperCommand) {
		rt := v.Type()
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			if !f.IsExported() || !holds(f.Type) {
				continue
			}
			fv, p := v.Field(i), path+"."+f.Name
			switch {
			case f.Type == helperT:
				out[p] = fv.Addr().Interface().(*HelperCommand)
			case f.Type.Kind() == reflect.Pointer && f.Type.Elem() == helperT:
				fv.Set(reflect.New(helperT))
				out[p] = fv.Interface().(*HelperCommand)
			case f.Type.Kind() == reflect.Pointer && f.Type.Elem().Kind() == reflect.Struct:
				fv.Set(reflect.New(f.Type.Elem()))
				fill(fv.Elem(), p, out)
			case f.Type.Kind() == reflect.Struct:
				fill(fv, p, out)
			default:
				t.Errorf("%s holds a HelperCommand inside a %s: extend this census and stampHelperWrapper to reach it", p, f.Type.Kind())
			}
		}
	}
	var c Config
	found := map[string]*HelperCommand{}
	fill(reflect.ValueOf(&c).Elem(), "Config", found)
	if len(found) < 3 {
		t.Fatalf("found %d helper commands (%v), want at least OCR rasterize, STT media and speech encode", len(found), found)
	}
	c.Env.HelperWrapper = "bwrap --"
	stampHelperWrapper(&c)
	for path, h := range found {
		if h.Wrapper != "bwrap --" {
			t.Errorf("%s was not stamped with the helper wrapper", path)
		}
	}
}
