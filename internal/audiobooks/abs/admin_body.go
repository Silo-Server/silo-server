package abs

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
)

// maxAdminBodyBytes bounds an admin route's JSON body.
const maxAdminBodyBytes = 1 << 20

// readABSBody reads a JSON request body as Express's json parser hands it
// to an Audiobookshelf controller: an empty body is {}, a body that is not
// JSON is refused with 400 (false), and a JSON value that is not an object
// has no fields. raw is the body as sent, for routes whose body is an array.
func readABSBody(w http.ResponseWriter, r *http.Request) (fields map[string]json.RawMessage, raw json.RawMessage, ok bool) {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxAdminBodyBytes+1))
	if err != nil || len(b) > maxAdminBodyBytes {
		writeABSStatus(w, http.StatusBadRequest)
		return nil, nil, false
	}
	fields = map[string]json.RawMessage{}
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return fields, json.RawMessage("{}"), true
	}
	if !json.Valid(b) || (b[0] != '{' && b[0] != '[') {
		// Express's strict parser takes only objects and arrays.
		writeABSStatus(w, http.StatusBadRequest)
		return nil, nil, false
	}
	if b[0] == '{' {
		_ = json.Unmarshal(b, &fields)
	}
	return fields, json.RawMessage(b), true
}

// JavaScript typeof names.
const (
	jsTypeString    = "string"
	jsTypeNumber    = "number"
	jsTypeBoolean   = "boolean"
	jsTypeObject    = "object"
	jsTypeUndefined = "undefined"
)

// jsTrue is a JSON true.
const jsTrue = "true"

// jsTypeOf is JavaScript's typeof for a JSON value; "undefined" when absent.
func jsTypeOf(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return jsTypeUndefined
	}
	switch raw[0] {
	case '"':
		return jsTypeString
	case 't', 'f':
		return jsTypeBoolean
	case '{', '[', 'n':
		return jsTypeObject
	default:
		return jsTypeNumber
	}
}

// jsIsNull reports a JSON null.
func jsIsNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

// jsIsArray reports a JSON array.
func jsIsArray(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && raw[0] == '['
}

// jsString returns a JSON string's value; false for any other value.
func jsString(raw json.RawMessage) (string, bool) {
	if jsTypeOf(raw) != jsTypeString {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// jsTruthy is JavaScript truthiness: absent, null, false, 0 and "" are
// false; objects and arrays, even empty, are true.
func jsTruthy(raw json.RawMessage) bool {
	switch jsTypeOf(raw) {
	case jsTypeUndefined:
		return false
	case jsTypeString:
		s, _ := jsString(raw)
		return s != ""
	case jsTypeBoolean:
		return string(bytes.TrimSpace(raw)) == jsTrue
	case jsTypeNumber:
		f, err := strconv.ParseFloat(string(bytes.TrimSpace(raw)), 64)
		return err == nil && f != 0
	default:
		return !jsIsNull(raw)
	}
}

// jsNumber is Number(v) where !isNaN(v): a JSON number, a boolean, or a
// string that reads as a number (blank is 0). false when isNaN(v) holds.
func jsNumber(raw json.RawMessage) (float64, bool) {
	switch jsTypeOf(raw) {
	case jsTypeNumber:
		f, err := strconv.ParseFloat(string(bytes.TrimSpace(raw)), 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	case jsTypeBoolean:
		if jsTruthy(raw) {
			return 1, true
		}
		return 0, true
	case jsTypeString:
		s, _ := jsString(raw)
		s = strings.TrimSpace(s)
		if s == "" {
			return 0, true
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	return 0, false
}

// jsonEqual reports whether two JSON values are the same value.
func jsonEqual(a, b json.RawMessage) bool {
	na, okA := normalizeJSON(a)
	nb, okB := normalizeJSON(b)
	return okA && okB && bytes.Equal(na, nb)
}

// normalizeJSON re-encodes a JSON value, sorting object keys.
func normalizeJSON(raw json.RawMessage) ([]byte, bool) {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil, false
	}
	out, err := json.Marshal(v)
	return out, err == nil
}
