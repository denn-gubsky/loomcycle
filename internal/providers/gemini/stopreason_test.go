package gemini

import "testing"

// Every finishReason Gemini documents maps to a stop reason on purpose: only
// a natural stop is a normal end. A filtered, recited, malformed or unknown
// end must not read as end_turn, or a caller takes an unfinished answer for a
// finished one.
func TestMapStopReason_OnlyANaturalStopIsANormalEnd(t *testing.T) {
	cases := map[string]string{
		"":                          "end_turn",
		"FINISH_REASON_UNSPECIFIED": "end_turn",
		"STOP":                      "end_turn",
		"MAX_TOKENS":                "max_tokens",
		"CONTINUATION":              "max_tokens",
		"SAFETY":                    "safety",
		"RECITATION":                "recitation",
		"LANGUAGE":                  "language",
		"OTHER":                     "other",
		"BLOCKLIST":                 "blocklist",
		"PROHIBITED_CONTENT":        "prohibited_content",
		"SPII":                      "spii",
		"MALFORMED_FUNCTION_CALL":   "malformed_function_call",
		"IMAGE_SAFETY":              "image_safety",
		"IMAGE_PROHIBITED_CONTENT":  "image_prohibited_content",
		"IMAGE_OTHER":               "image_other",
		"NO_IMAGE":                  "no_image",
		"IMAGE_RECITATION":          "image_recitation",
		"UNEXPECTED_TOOL_CALL":      "unexpected_tool_call",
		"TOO_MANY_TOOL_CALLS":       "too_many_tool_calls",
		"MISSING_THOUGHT_SIGNATURE": "missing_thought_signature",
		"MALFORMED_RESPONSE":        "malformed_response",
		"ESCALATION":                "escalation",
		"PUP_LIMITED_DISABLED":      "pup_limited_disabled",
		// A value added to the API after this list: kept, lower-cased, so the
		// caller sees it rather than a normal end.
		"SOME_NEW_REASON": "some_new_reason",
	}
	for in, want := range cases {
		if got := mapStopReason(in); got != want {
			t.Errorf("mapStopReason(%q) = %q, want %q", in, got, want)
		}
	}
}
