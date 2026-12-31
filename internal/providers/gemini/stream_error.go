package gemini

import (
	"bytes"
	"encoding/json"
)

// frameError reads the "error" member of a stream frame: a failure Google hit
// after it had answered 200, in the shape of its HTTP errors (google.rpc.Status
// with an HTTP code). ok is false when the frame reports none. status is that
// HTTP code, 0 when unknown.
func frameError(raw json.RawMessage) (status int, msg string, ok bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" || string(raw) == "{}" {
		return 0, "", false
	}
	var text string
	if json.Unmarshal(raw, &text) == nil { // a proxy's own shape
		return 0, text, text != ""
	}
	var e struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	}
	bad := json.Unmarshal(raw, &e) != nil
	status = e.Code
	if status < 400 || status > 599 {
		status = rpcStatus[e.Status]
	}
	switch {
	case bad, e.Message == "" && e.Status == "":
		return status, "the server reported an error in the stream", true
	case e.Status == "":
		return status, e.Message, true
	}
	return status, e.Status + ": " + e.Message, true
}

// rpcStatus is the HTTP code of the google.rpc codes the API answers with.
var rpcStatus = map[string]int{
	"INVALID_ARGUMENT":    400,
	"FAILED_PRECONDITION": 400,
	"UNAUTHENTICATED":     401,
	"PERMISSION_DENIED":   403,
	"NOT_FOUND":           404,
	"RESOURCE_EXHAUSTED":  429,
	"INTERNAL":            500,
	"UNKNOWN":             500,
	"UNAVAILABLE":         503,
	"DEADLINE_EXCEEDED":   504,
}
