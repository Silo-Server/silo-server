package httpstream

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// serverOrder is every offered coding, in the order codings lists them.
var serverOrder = func() (order [len(codings)]int) {
	for i := range order {
		order[i] = i
	}
	return order
}()

// Codings returns the content codings the compressor produces, most preferred
// first: zstd, br, gzip. Passed to NegotiateCoding as the offer, it
// negotiates as the compressor does.
func Codings() []string {
	names := make([]string, len(codings))
	for i, c := range codings {
		names[i] = c.name
	}
	return names
}

// NegotiateCoding returns the content coding for a response to a request
// with these Accept-Encoding field lines, by the rules the compressor
// applies, or "" for identity, and whether the request accepts identity.
// offered names the codings the caller can produce, most preferred first,
// from those Codings returns; a handler holding precompressed br and gzip
// copies offers []string{"br", "gzip"}, and an empty offer leaves identity
// alone. identityOK lets a caller that picked a coding still send identity
// where it must, such as for a Range request or a body too short to gain.
// An empty coding with identityOK false means the request accepts nothing
// offered; RFC 9110 12.5.3 lets the caller send identity anyway, as the
// compressor does, or answer 406 before acting on the request.
//
// The coding is the offered one the client weights highest, ties going to
// the earlier offer, unless identity outweighs it. A coding weighted q=0 is
// refused, `*` sets the weight of every coding the field does not name
// (identity included), x-gzip names gzip, and an element with a malformed
// weight is ignored (RFC 9110 12.5.3). A missing or empty field gets identity.
func NegotiateCoding(acceptEncoding, offered []string) (codingName string, identityOK bool) {
	var picked [len(codings)]int
	order := picked[:0]
	for _, name := range offered {
		if i := codingIndex(name); i >= 0 && !slices.Contains(order, i) {
			order = append(order, i)
		}
	}
	best, identityRefused := negotiate(acceptEncoding, order)
	if best != nil {
		codingName = best.name
	}
	return codingName, !identityRefused
}

// negotiate is NegotiateCoding over indexes into codings: it returns the
// coding to apply, or nil for identity, and whether the field weights
// identity q=0.
func negotiate(values []string, order []int) (best *coding, identityRefused bool) {
	weights, star, identity := acceptWeights(values)
	bestQ := 0.0
	for _, i := range order {
		q := weights[i]
		if q < 0 {
			q = star
		}
		if q > bestQ {
			best, bestQ = codings[i], q
		}
	}
	if identity < 0 {
		identity = star
	}
	if identity > bestQ {
		best = nil
	}
	return best, identity == 0
}

// AcceptsGzip reports whether Accept-Encoding field lines admit a gzip body
// over identity: NegotiateCoding with gzip as the only offer picks it.
func AcceptsGzip(values []string) bool {
	c, _ := NegotiateCoding(values, []string{codingGzip})
	return c == codingGzip
}

// CodingAcceptable reports whether Accept-Encoding field lines admit a body
// in codingName at all, not only as the preferred coding: "" or "identity"
// unless the field weights it q=0, and zstd, br or gzip only when the field
// weights it (or `*`) above zero. A coding NegotiateCoding cannot name is not
// acceptable.
func CodingAcceptable(acceptEncoding []string, codingName string) bool {
	if isIdentity(codingName) {
		_, identityOK := NegotiateCoding(acceptEncoding, nil)
		return identityOK
	}
	i := codingIndex(codingName)
	if i < 0 {
		return false
	}
	weights, star, _ := acceptWeights(acceptEncoding)
	q := weights[i]
	if q < 0 {
		q = star
	}
	return q > 0
}

// RelayAcceptEncoding returns the Accept-Encoding a relay sends upstream so
// it can pass the upstream's encoded body to the client unchanged: the
// client's weights for zstd, br, gzip and identity, dropping codings this
// package cannot produce, or "identity" when the client accepts none of
// them. Setting the field explicitly also keeps Go's http.Transport from
// asking for gzip itself and decoding the body, which drops Content-Length.
func RelayAcceptEncoding(clientAcceptEncoding []string) string {
	weights, star, identity := acceptWeights(clientAcceptEncoding)
	if identity < 0 {
		identity = star
	}
	var b strings.Builder
	for i, c := range codings {
		q := weights[i]
		if q < 0 {
			q = star
		}
		if q > 0 {
			appendWeighted(&b, c.name, q)
		}
	}
	if b.Len() == 0 && identity != 0 {
		return "identity"
	}
	if identity >= 0 {
		appendWeighted(&b, "identity", identity)
	}
	return b.String()
}

func appendWeighted(b *strings.Builder, name string, q float64) {
	if b.Len() > 0 {
		b.WriteString(", ")
	}
	b.WriteString(name)
	if q < 1 {
		b.WriteString(";q=")
		b.WriteString(strconv.FormatFloat(q, 'f', -1, 64))
	}
}

// acceptWeights reads Accept-Encoding field lines into a weight per offered
// coding, the `*` weight, and the identity weight; -1 marks one not named.
func acceptWeights(values []string) (weights [len(codings)]float64, star, identity float64) {
	for i := range weights {
		weights[i] = -1
	}
	star, identity = -1.0, -1.0
	for _, value := range values {
		for element := range strings.SplitSeq(value, ",") {
			name, params, _ := strings.Cut(element, ";")
			name = strings.TrimSpace(name)
			q, ok := qValue(params)
			if !ok || name == "" {
				continue
			}
			switch {
			case name == "*":
				star = q
			case strings.EqualFold(name, "identity"):
				identity = q
			default:
				if i := codingIndex(name); i >= 0 {
					weights[i] = q
				}
			}
		}
	}
	return weights, star, identity
}

// qValue reads the weight from an element's parameters: 1 when it has none,
// and false when the weight is not a number in [0, 1].
func qValue(params string) (float64, bool) {
	q := 1.0
	for param := range strings.SplitSeq(params, ";") {
		key, value, _ := strings.Cut(strings.TrimSpace(param), "=")
		if !strings.EqualFold(strings.TrimSpace(key), "q") {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || v < 0 || v > 1 {
			return 0, false
		}
		q = v
	}
	return q, true
}

// AddVary adds token to h's Vary field unless a Vary line already lists it,
// compared case-insensitively, or lists "*" (RFC 9110 12.5.5), so layers that
// each vary on the same field name it once.
//
// The compressor adds Accept-Encoding to every response whose coding it
// negotiates. It cannot do so on a 304, which carries no Content-Type to say
// whether the route negotiates, so a route whose 200 is negotiated calls
// AddVary(h, "Accept-Encoding") on its own 304: RFC 9110 15.4.5 has a 304
// carry the Vary its 200 would.
func AddVary(h http.Header, token string) {
	for _, line := range h.Values("Vary") {
		for v := range strings.SplitSeq(line, ",") {
			if v = strings.TrimSpace(v); v == "*" || strings.EqualFold(v, token) {
				return
			}
		}
	}
	h.Add("Vary", token)
}
