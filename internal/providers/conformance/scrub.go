package conformance

import (
	"fmt"
	"regexp"
)

var (
	// scrubbedString are the fields that identify an account, a request or a
	// conversation, or that seal one (the reasoning signatures).
	scrubbedString = regexp.MustCompile(`"(id|request_id|responseId|system_fingerprint|signature|thoughtSignature|obfuscation|user|organization)"(\s*:\s*)"([^"\\]+)"`)
	scrubbedTime   = regexp.MustCompile(`"(created_at)"(\s*:\s*)"[^"]*"`)
	scrubbedEpoch  = regexp.MustCompile(`"(created)"(\s*:\s*)\d+`)
)

// Scrub removes from a response body what must not be published. Equal values
// stay equal, so an id that ties two frames together still does. A scrubbed
// body is unchanged by it, which is how the test knows every file is one.
func Scrub(body []byte) []byte {
	seen := map[string]string{}
	body = scrubbedString.ReplaceAllFunc(body, func(m []byte) []byte {
		p := scrubbedString.FindSubmatch(m)
		v, ok := seen[string(p[3])]
		if !ok {
			v = fmt.Sprintf("scrubbed-%d", len(seen)+1)
			seen[string(p[3])] = v
		}
		return fmt.Appendf(nil, `"%s"%s"%s"`, p[1], p[2], v)
	})
	body = scrubbedTime.ReplaceAll(body, []byte(`"$1"$2"2026-01-01T00:00:00Z"`))
	return scrubbedEpoch.ReplaceAll(body, []byte(`"$1"${2}0`))
}
