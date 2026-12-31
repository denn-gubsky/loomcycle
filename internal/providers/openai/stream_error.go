package openai

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// frameError reads the "error" member of a stream frame: a failure the server
// hit after it had answered 200. OpenAI and most compatible servers send an
// object, some a bare string. ok is false when the frame reports none.
//
// status is the HTTP status the same error has outside a stream, 0 when the
// frame does not say in a way we know.
func frameError(raw json.RawMessage) (status int, msg string, ok bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return 0, "", false
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return 0, text, text != ""
	}
	var e struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		// Code is a name (OpenAI), an HTTP status (vLLM, llama.cpp), or a
		// status written as a string.
		Code any `json:"code"`
	}
	if json.Unmarshal(raw, &e) != nil {
		// Not a shape we know, but an error all the same.
		return 0, "the server reported an error in the stream", true
	}
	var code string
	switch v := e.Code.(type) {
	case string:
		code = v
		if n, err := strconv.Atoi(v); err == nil {
			status = n
		}
	case float64:
		status = int(v)
	}
	if status < 400 || status > 599 {
		status = 0
	}
	// The code is the more exact of the two names: insufficient_quota has the
	// type of a plain bad request on some servers.
	for _, name := range []string{code, e.Type} {
		if status == 0 {
			status = errorNameStatus[strings.ToLower(name)]
		}
	}
	name := e.Type
	if name == "" {
		name = code
	}
	switch {
	case name == "" && e.Message == "" && status == 0:
		return 0, "", false // an empty object
	case name == "" && e.Message == "":
		return status, "the server reported an error in the stream", true
	case name == "":
		return status, e.Message, true
	}
	return status, name + ": " + e.Message, true
}

// errorNameStatus is the HTTP status of the error names that servers on this
// dialect use, lower-cased: OpenAI's types and codes, and the exception names
// vLLM sends as a type.
var errorNameStatus = map[string]int{
	"invalid_request_error":   400,
	"badrequesterror":         400,
	"context_length_exceeded": 400,
	"authentication_error":    401,
	"invalid_api_key":         401,
	"permission_error":        403,
	"permission_denied_error": 403,
	"not_found_error":         404,
	"notfounderror":           404,
	"model_not_found":         404,
	"rate_limit_error":        429,
	"rate_limit_exceeded":     429,
	"insufficient_quota":      429,
	"server_error":            500,
	"internal_error":          500,
	"internal_server_error":   500,
	"internalservererror":     500,
	"api_error":               500,
	"service_unavailable":     503,
	"overloaded_error":        503,
	"timeout":                 504,
}
