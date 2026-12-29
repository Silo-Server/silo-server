package apibench

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"reflect"
	"strconv"
	"strings"
)

// Reserved per-request variable names. They are never expanded from the
// environment at load time.
const (
	varSeq      = "seq"
	varUUID     = "uuid"
	varWorker   = "worker"
	varRun      = "run"
	varIdentity = "identity"
)

// sessionIDVar is the variable capture_session_id sets.
const sessionIDVar = "session_id"

var reservedVars = []string{varSeq, varUUID, varWorker, varRun, varIdentity}

// expandEnv replaces ${NAME} with the environment variable NAME so plans can
// be committed without credentials. Names in keep are left as ${NAME} even
// when the environment defines them (request-time variables), and so are
// names the environment does not define.
func expandEnv(s string, keep map[string]bool) string {
	return os.Expand(s, func(name string) string {
		if !keep[name] {
			if v, ok := os.LookupEnv(name); ok {
				return v
			}
		}
		return "${" + name + "}"
	})
}

// expandVars replaces every ${name} in s using lookup. A name lookup cannot
// resolve is an error: the request is not sent with a blank in its place.
func expandVars(s string, lookup func(string) (string, bool)) (string, error) {
	if !strings.Contains(s, "${") {
		return s, nil
	}
	var b strings.Builder
	var missing []string
	for {
		i := strings.Index(s, "${")
		if i < 0 {
			b.WriteString(s)
			break
		}
		j := strings.IndexByte(s[i+2:], '}')
		if j < 0 {
			b.WriteString(s)
			break
		}
		b.WriteString(s[:i])
		name := s[i+2 : i+2+j]
		if v, ok := lookup(name); ok {
			b.WriteString(v)
		} else {
			missing = append(missing, name)
		}
		s = s[i+3+j:]
	}
	if len(missing) > 0 {
		return "", fmt.Errorf("unresolved variable ${%s}", strings.Join(missing, "}, ${"))
	}
	return b.String(), nil
}

// decodeJSON parses a response body, keeping numbers exact so a captured
// integer id is substituted as written.
func decodeJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	// One JSON value: a second value or trailing garbage is not a match.
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after the JSON value")
	}
	return v, nil
}

// lookupJSON walks a dotted path ("MediaSources.0.Id"); integer segments
// index arrays. The empty path is the document itself.
func lookupJSON(doc any, path string) (any, bool) {
	if path == "" {
		return doc, true
	}
	cur := doc
	for _, seg := range strings.Split(path, ".") {
		switch v := cur.(type) {
		case map[string]any:
			next, ok := v[seg]
			if !ok {
				return nil, false
			}
			cur = next
		case []any:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(v) {
				return nil, false
			}
			cur = v[i]
		default:
			return nil, false
		}
	}
	return cur, true
}

// jsonString renders a captured value for substitution: strings verbatim,
// everything else as compact JSON.
func jsonString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(raw)
}

// jsonEqual compares a document value with an expected JSON literal.
// Numbers compare by exact value, so 1 equals 1.0 but 2^53+1 is not 2^53.
func jsonEqual(got any, want json.RawMessage) bool {
	exp, err := decodeJSON(want)
	if err != nil {
		return false
	}
	gn, gok := got.(json.Number)
	en, eok := exp.(json.Number)
	if gok && eok {
		gr, ok1 := new(big.Rat).SetString(gn.String())
		er, ok2 := new(big.Rat).SetString(en.String())
		return ok1 && ok2 && gr.Cmp(er) == 0
	}
	return reflect.DeepEqual(got, exp)
}

// jsonLen is the length of an array, object, or string; -1 otherwise.
func jsonLen(v any) int {
	switch x := v.(type) {
	case []any:
		return len(x)
	case map[string]any:
		return len(x)
	case string:
		return len(x)
	}
	return -1
}
