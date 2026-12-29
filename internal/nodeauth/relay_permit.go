package nodeauth

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
)

// The operations a relay permit can allow. Each is one route of a transcode
// node; RelayRouteOf holds the table.
const (
	// RelayOpManifest is GET /transcode/{transport}/master.m3u8.
	RelayOpManifest = "manifest"
	// RelayOpSegment is GET /transcode/{transport}/segment/{name}.
	RelayOpSegment = "segment"
	// RelayOpSegmentAck is POST /transcode/{transport}/segment/{name}/downloaded.
	RelayOpSegmentAck = "segment_ack"
	// RelayOpRemux is GET or HEAD /remux/{transport}.
	RelayOpRemux = "remux"
	// RelayOpArtifact is GET or HEAD /downloads/artifacts/{artifact}.
	RelayOpArtifact = "artifact"
)

// relayOps lists the operations in canonical order, with the kind of resource
// each is for.
var relayOps = []struct {
	name      string
	transport bool
}{
	{RelayOpManifest, true},
	{RelayOpSegment, true},
	{RelayOpSegmentAck, true},
	{RelayOpRemux, true},
	{RelayOpArtifact, false},
}

// relayOpRank is op's place in the canonical order, and whether it is an
// operation on a transport. An unknown op ranks after every known one.
func relayOpRank(op string) (rank int, transport, ok bool) {
	for i, known := range relayOps {
		if known.name == op {
			return i, known.transport, true
		}
	}
	return len(relayOps), false, false
}

// canonicalRelayOps returns ops sorted into canonical order without
// repeats. Unknown ops are kept, last, for validate to refuse.
func canonicalRelayOps(ops []string) []string {
	sorted := slices.Clone(ops)
	slices.SortStableFunc(sorted, func(a, b string) int {
		rankA, _, _ := relayOpRank(a)
		rankB, _, _ := relayOpRank(b)
		return rankA - rankB
	})
	return slices.Compact(sorted)
}

const (
	// relayPermitPrefix opens an encoded permit and names its encoding.
	relayPermitPrefix = "srp1."
	// maxRelayPermitBytes bounds an encoded permit. A real one is under 300
	// bytes.
	maxRelayPermitBytes = 1024
	// maxRelayIDBytes bounds a transport or artifact id, as the transcode
	// node's own routes do.
	maxRelayIDBytes = 128
)

// RelayPermit is what the core allows one proxy to relay from one transcode
// node: the listed operations on one transport or one artifact, until Exp.
type RelayPermit struct {
	// V is the permit version, RelayPermitVersion.
	V int `json:"v"`
	// ProxyID is the proxy the permit was minted for. The node cannot check
	// it: whoever holds the permit's signing key is that proxy, because the
	// core wraps the key under that proxy's own key. It is there for the
	// node's logs and the proxy's own check.
	ProxyID int `json:"pxy"`
	// NodeID is the transcode node the permit is for.
	NodeID int `json:"nid"`
	// Transport is the transcode transport id the permit covers, the
	// {session_id} of the node's /transcode and /remux routes. Exactly one of
	// Transport and Artifact is set.
	Transport string `json:"tr,omitempty"`
	// Artifact is the download artifact id the permit covers.
	Artifact string `json:"art,omitempty"`
	// Ops are the allowed operations, in canonical order: transport
	// operations for a Transport, RelayOpArtifact alone for an Artifact.
	Ops []string `json:"ops"`
	// Exp is the Unix second the permit expires at, by the node's clock.
	Exp int64 `json:"exp"`
}

// validRelayID reports whether id is a transport or artifact id as the
// transcode node accepts them in a path: 1 to 128 of [A-Za-z0-9_-]. Such an
// id is one path segment that reads the same escaped and unescaped.
func validRelayID(id string) bool {
	if id == "" || len(id) > maxRelayIDBytes {
		return false
	}
	for i := range len(id) {
		c := id[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// validate reports whether p is a permit this version may mint or accept,
// apart from its expiry.
func (p *RelayPermit) validate() error {
	if p.V != RelayPermitVersion || p.ProxyID <= 0 || p.NodeID <= 0 || p.Exp <= 0 {
		return ErrRelayPermit
	}
	forTransport := p.Transport != ""
	if forTransport == (p.Artifact != "") || !validRelayID(p.Transport+p.Artifact) {
		return ErrRelayPermit
	}
	if len(p.Ops) == 0 {
		return ErrRelayPermit
	}
	last := -1
	for _, op := range p.Ops {
		rank, transport, ok := relayOpRank(op)
		if !ok || transport != forTransport || rank <= last {
			return ErrRelayPermit
		}
		last = rank
	}
	return nil
}

// encode is p in its one encoded form: the prefix and the unpadded base64url
// of its JSON, fields in declaration order.
func (p *RelayPermit) encode() (string, error) {
	// Marshal cannot fail on integers, strings and a string slice.
	payload, _ := json.Marshal(p)
	encoded := relayPermitPrefix + base64.RawURLEncoding.EncodeToString(payload)
	if len(encoded) > maxRelayPermitBytes {
		return "", ErrRelayPermit
	}
	return encoded, nil
}

// ParseRelayPermit decodes an encoded permit. It accepts only the canonical
// form, the exact string MintRelayPermit produces for the same fields, and
// refuses unknown fields: a node that ignored a field it does not know could
// drop a restriction the core meant.
//
// It does not authenticate the permit. Only VerifyRelay does; a proxy reads
// its own permit with this to learn what it was given.
func ParseRelayPermit(permit string) (*RelayPermit, error) {
	if len(permit) > maxRelayPermitBytes {
		return nil, ErrRelayPermit
	}
	encoded, ok := strings.CutPrefix(permit, relayPermitPrefix)
	if !ok {
		return nil, ErrRelayPermit
	}
	payload, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return nil, ErrRelayPermit
	}
	var parsed RelayPermit
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&parsed); err != nil {
		return nil, ErrRelayPermit
	}
	if err := parsed.validate(); err != nil {
		return nil, err
	}
	// Re-encoding settles everything the decoder is lenient about: field
	// order and case, repeated fields, whitespace and trailing bytes.
	if canonical, err := parsed.encode(); err != nil || canonical != permit {
		return nil, ErrRelayPermit
	}
	return &parsed, nil
}

// RelayRoute is the relay operation a request to a transcode node performs
// and the one resource it names.
type RelayRoute struct {
	// Op is one of the RelayOp constants.
	Op string
	// Transport is set for the transcode and remux routes, Artifact for the
	// artifact route.
	Transport, Artifact string
}

// RelayRouteOf names the relay operation of a request by its method and its
// escaped path as the node serves it. These five routes are everything a
// relay permit can ever cover; ok is false for any other request, and for an
// id that is not a plain path segment.
//
//	GET        /transcode/{transport}/master.m3u8                manifest
//	GET        /transcode/{transport}/segment/{name}             segment
//	POST       /transcode/{transport}/segment/{name}/downloaded  segment_ack
//	GET, HEAD  /remux/{transport}                                remux
//	GET, HEAD  /downloads/artifacts/{artifact}                   artifact
func RelayRouteOf(method, escapedPath string) (RelayRoute, bool) {
	rest, ok := strings.CutPrefix(escapedPath, "/")
	if !ok {
		return RelayRoute{}, false
	}
	parts := strings.Split(rest, "/")
	get := method == http.MethodGet
	getOrHead := get || method == http.MethodHead
	var route RelayRoute
	switch parts[0] {
	case "transcode":
		segment := len(parts) >= 4 && parts[2] == "segment" && parts[3] != ""
		switch {
		case len(parts) == 3 && parts[2] == "master.m3u8" && get:
			route = RelayRoute{Op: RelayOpManifest, Transport: parts[1]}
		case len(parts) == 4 && segment && get:
			route = RelayRoute{Op: RelayOpSegment, Transport: parts[1]}
		case len(parts) == 5 && segment && parts[4] == "downloaded" && method == http.MethodPost:
			route = RelayRoute{Op: RelayOpSegmentAck, Transport: parts[1]}
		}
	case "remux":
		if len(parts) == 2 && getOrHead {
			route = RelayRoute{Op: RelayOpRemux, Transport: parts[1]}
		}
	case "downloads":
		if len(parts) == 3 && parts[1] == "artifacts" && getOrHead {
			route = RelayRoute{Op: RelayOpArtifact, Artifact: parts[2]}
		}
	}
	if route.Op == "" || !validRelayID(route.Transport+route.Artifact) {
		return RelayRoute{}, false
	}
	return route, true
}

// Allows reports whether p covers route: its operation is one of p's, and it
// names p's transport or artifact. It does not look at p's node or expiry.
func (p *RelayPermit) Allows(route RelayRoute) bool {
	if route.Transport == "" && route.Artifact == "" {
		return false
	}
	return route.Transport == p.Transport && route.Artifact == p.Artifact && slices.Contains(p.Ops, route.Op)
}
