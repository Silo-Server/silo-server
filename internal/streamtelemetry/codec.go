package streamtelemetry

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/httpstream"
)

const (
	codecVersion = 1
	maxWireSlice = 100_000
	maxWireMap   = 4_096
)

type errUnsupportedCodecVersion struct{ Version int }

func (e errUnsupportedCodecVersion) Error() string {
	return fmt.Sprintf("unsupported stream telemetry codec version %d", e.Version)
}

type wireSubject struct {
	Kind SubjectKind `json:"k,omitempty"`
	ID   string      `json:"id,omitempty"`
}

type wireClientVariant struct {
	Name    string `json:"n,omitempty"`
	Version string `json:"v,omitempty"`
	Build   string `json:"b,omitempty"`
	Channel string `json:"c,omitempty"`
}

type wireTransport struct {
	PathKind       PathKind `json:"k,omitempty"`
	Class          string   `json:"c,omitempty"`
	HostID         string   `json:"h,omitempty"`
	AddressFamily  string   `json:"f,omitempty"`
	LocalPort      int      `json:"lp,omitempty"`
	PeerPort       int      `json:"pp,omitempty"`
	PathGeneration uint64   `json:"g,omitempty"`
}

type wireRouteActivity struct {
	Method             string `json:"m,omitempty"`
	Pattern            string `json:"p,omitempty"`
	Role               Role   `json:"r,omitempty"`
	Class              Class  `json:"c,omitempty"`
	CapRelevant        bool   `json:"cr,omitempty"`
	Open               int    `json:"o,omitempty"`
	Requests           int64  `json:"rq,omitempty"`
	BytesAccepted      int64  `json:"b,omitempty"`
	LastByteAccepted   int64  `json:"lb,omitempty"`
	LastObservationEnd int64  `json:"le,omitempty"`
}

type wireIdentityConflict struct {
	Field      string `json:"f,omitempty"`
	Existing   string `json:"e,omitempty"`
	Offered    string `json:"o,omitempty"`
	ObservedAt int64  `json:"at,omitempty"`
}

type wireSession struct {
	V                           int                                `json:"v"`
	Subject                     wireSubject                        `json:"sub,omitzero"`
	ProfileID                   string                             `json:"pid,omitempty"`
	SessionID                   string                             `json:"sid,omitempty"`
	MediaFileID                 int                                `json:"mfid,omitempty"`
	PlayMethod                  string                             `json:"pm,omitempty"`
	MediaFileIDs                []int                              `json:"mfids,omitempty"`
	MediaFileIDsOverflowed      bool                               `json:"mfido,omitempty"`
	PlayMethods                 []string                           `json:"pms,omitempty"`
	PlayMethodsOverflowed       bool                               `json:"pmo,omitempty"`
	StartedAt                   int64                              `json:"st,omitempty"`
	StartedAtSource             StartedAtSource                    `json:"sts,omitempty"`
	StartedAtDegraded           bool                               `json:"std,omitempty"`
	BytesAccepted               int64                              `json:"ba,omitempty"`
	LastByteAccepted            int64                              `json:"lb,omitempty"`
	LastObservationEnd          int64                              `json:"le,omitempty"`
	OpenObservations            int                                `json:"oo,omitempty"`
	RealtimeConnectionAlive     bool                               `json:"rt,omitempty"`
	RequestCount                int64                              `json:"rc,omitempty"`
	Routes                      []wireRouteActivity                `json:"routes,omitempty"`
	RoutesOverflowed            bool                               `json:"ro,omitempty"`
	ViewerIPs                   []string                           `json:"ips,omitempty"`
	ViewerIPsOverflowed         bool                               `json:"ipso,omitempty"`
	DeviceIDs                   []string                           `json:"dids,omitempty"`
	DeviceIDsOverflowed         bool                               `json:"didso,omitempty"`
	ClientVariants              []wireClientVariant                `json:"clients,omitempty"`
	ClientVariantsOverflowed    bool                               `json:"clientso,omitempty"`
	Transports                  []wireTransport                    `json:"tps,omitempty"`
	TransportsOverflowed        bool                               `json:"tpso,omitempty"`
	UserAgents                  []string                           `json:"uas,omitempty"`
	UserAgentsOverflowed        bool                               `json:"uaso,omitempty"`
	TokenIssuedAts              []int64                            `json:"tiats,omitempty"`
	TokenIssuedAtsOverflowed    bool                               `json:"tiatso,omitempty"`
	TokenIssuedAtSources        map[TokenIssuedAtSource]int64      `json:"tis,omitempty"`
	Outcomes                    map[httpstream.StreamOutcome]int64 `json:"out,omitempty"`
	HasIdentityConflict         bool                               `json:"hic,omitempty"`
	IdentityConflicts           []wireIdentityConflict             `json:"ics,omitempty"`
	IdentityConflictsOverflowed bool                               `json:"icso,omitempty"`
}

type wireTransfer struct {
	V                  int                                `json:"v"`
	ID                 string                             `json:"id,omitempty"`
	Subject            wireSubject                        `json:"sub,omitzero"`
	ProfileID          string                             `json:"pid,omitempty"`
	MediaFileID        int                                `json:"mfid,omitempty"`
	Method             string                             `json:"m,omitempty"`
	Pattern            string                             `json:"p,omitempty"`
	Role               Role                               `json:"r,omitempty"`
	StartedAt          int64                              `json:"sa,omitempty"`
	BytesAccepted      int64                              `json:"ba,omitempty"`
	LastByteAccepted   int64                              `json:"lb,omitempty"`
	LastObservationEnd int64                              `json:"le,omitempty"`
	OpenObservations   int                                `json:"oo,omitempty"`
	RequestCount       int64                              `json:"rc,omitempty"`
	ViewerIP           string                             `json:"ip,omitempty"`
	DeviceID           string                             `json:"did,omitempty"`
	Client             wireClientVariant                  `json:"client,omitzero"`
	UserAgent          string                             `json:"ua,omitempty"`
	Outcomes           map[httpstream.StreamOutcome]int64 `json:"out,omitempty"`
}

type publisherMeta struct {
	V                        int    `json:"v"`
	PublisherID              string `json:"pid,omitempty"`
	NodeID                   string `json:"nid,omitempty"`
	Epoch                    int64  `json:"ep,omitempty"`
	Sequence                 uint64 `json:"sq,omitempty"`
	CapturedAtUnixNano       int64  `json:"cap,omitempty"`
	Truncated                bool   `json:"tr,omitempty"`
	DroppedObservations      int64  `json:"do,omitempty"`
	DroppedBytes             int64  `json:"db,omitempty"`
	UnattributedObservations int64  `json:"uo,omitempty"`
	UnattributedBytes        int64  `json:"ub,omitempty"`
	SessionCount             int    `json:"sc,omitempty"`
	TransferCount            int    `json:"tc,omitempty"`
}

func timeToUnixNano(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.UnixNano()
}

func timeFromUnixNano(value int64) time.Time {
	if value == 0 {
		return time.Time{}
	}
	return time.Unix(0, value)
}

// checkVersion validates the version a record already carries. It takes the
// decoded field rather than the raw bytes: every wire type embeds V, so parsing
// the payload a second time into a throwaway header struct doubled the JSON work
// of every record in a merged-view rebuild — measured at ~347 ms for 50 000
// sessions, all of it decode.
func checkVersion(version int) error {
	if version != codecVersion {
		return errUnsupportedCodecVersion{Version: version}
	}
	return nil
}

func encodeSession(value SessionView) ([]byte, error) {
	return encodeSessionBounded(value, maxSessionEncodedBytes, maxSessionStringBytes)
}

func encodeSessionBounded(value SessionView, encodedLimit, stringLimit int) ([]byte, error) {
	if len(value.TokenIssuedAtSources) > maxWireMap || len(value.Outcomes) > maxWireMap || !wireCollectionsFit(len(value.MediaFileIDs), len(value.PlayMethods), len(value.Routes), len(value.ViewerIPs), len(value.DeviceIDs), len(value.ClientVariants), len(value.Transports), len(value.UserAgents), len(value.TokenIssuedAts), len(value.IdentityConflicts)) {
		return nil, errRecordBounds
	}
	w := wireSession{V: codecVersion, Subject: wireSubject{Kind: value.Subject.Kind, ID: value.Subject.ID}, ProfileID: value.ProfileID,
		SessionID: value.SessionID, MediaFileID: value.MediaFileID, PlayMethod: value.PlayMethod,
		MediaFileIDs: value.MediaFileIDs, MediaFileIDsOverflowed: value.MediaFileIDsOverflowed,
		PlayMethods: value.PlayMethods, PlayMethodsOverflowed: value.PlayMethodsOverflowed,
		StartedAt: timeToUnixNano(value.StartedAt), StartedAtSource: value.StartedAtSource, StartedAtDegraded: value.StartedAtDegraded,
		BytesAccepted: value.BytesAccepted, LastByteAccepted: timeToUnixNano(value.LastByteAccepted), LastObservationEnd: timeToUnixNano(value.LastObservationEnd),
		OpenObservations: value.OpenObservations, RealtimeConnectionAlive: value.RealtimeConnectionAlive, RequestCount: value.RequestCount,
		RoutesOverflowed: value.RoutesOverflowed, ViewerIPs: value.ViewerIPs, ViewerIPsOverflowed: value.ViewerIPsOverflowed,
		DeviceIDs: value.DeviceIDs, DeviceIDsOverflowed: value.DeviceIDsOverflowed, UserAgents: value.UserAgents, UserAgentsOverflowed: value.UserAgentsOverflowed,
		TokenIssuedAtsOverflowed: value.TokenIssuedAtsOverflowed,
		TokenIssuedAtSources:     value.TokenIssuedAtSources, Outcomes: value.Outcomes, HasIdentityConflict: value.HasIdentityConflict,
		IdentityConflictsOverflowed: value.IdentityConflictsOverflowed, ClientVariantsOverflowed: value.ClientVariantsOverflowed,
		TransportsOverflowed: value.TransportsOverflowed}
	for _, route := range value.Routes {
		w.Routes = append(w.Routes, wireRouteActivity{Method: route.Method, Pattern: route.Pattern, Role: route.Role, Class: route.Class, CapRelevant: route.CapRelevant, Open: route.Open, Requests: route.Requests, BytesAccepted: route.BytesAccepted, LastByteAccepted: timeToUnixNano(route.LastByteAccepted), LastObservationEnd: timeToUnixNano(route.LastObservationEnd)})
	}
	for _, client := range value.ClientVariants {
		w.ClientVariants = append(w.ClientVariants, wireClientVariant(client))
	}
	for _, transport := range value.Transports {
		w.Transports = append(w.Transports, wireTransport(transport))
	}
	for _, issued := range value.TokenIssuedAts {
		w.TokenIssuedAts = append(w.TokenIssuedAts, timeToUnixNano(issued))
	}
	for _, conflict := range value.IdentityConflicts {
		w.IdentityConflicts = append(w.IdentityConflicts, wireIdentityConflict{Field: conflict.Field, Existing: conflict.Existing, Offered: conflict.Offered, ObservedAt: timeToUnixNano(conflict.ObservedAt)})
	}
	if err := validateSessionWire(w, stringLimit); err != nil {
		return nil, err
	}
	return marshalBounded(w, encodedLimit)
}

func decodeSession(data []byte) (SessionView, error) {
	return decodeSessionBounded(data, maxSessionEncodedBytes, maxSessionStringBytes)
}

func decodeSessionBounded(data []byte, encodedLimit, stringLimit int) (SessionView, error) {
	if !validEncoded(data, encodedLimit) {
		return SessionView{}, errRecordBounds
	}
	var w wireSession
	if err := json.Unmarshal(data, &w); err != nil {
		return SessionView{}, err
	}
	if err := checkVersion(w.V); err != nil {
		return SessionView{}, err
	}
	if err := validateSessionWire(w, stringLimit); err != nil {
		return SessionView{}, err
	}
	if w.TokenIssuedAtSources == nil {
		w.TokenIssuedAtSources = make(map[TokenIssuedAtSource]int64)
	}
	if w.Outcomes == nil {
		w.Outcomes = make(map[httpstream.StreamOutcome]int64)
	}
	v := SessionView{Subject: Subject{Kind: w.Subject.Kind, ID: w.Subject.ID}, ProfileID: w.ProfileID, SessionID: w.SessionID,
		MediaFileID: w.MediaFileID, PlayMethod: w.PlayMethod, MediaFileIDs: w.MediaFileIDs, MediaFileIDsOverflowed: w.MediaFileIDsOverflowed,
		PlayMethods: w.PlayMethods, PlayMethodsOverflowed: w.PlayMethodsOverflowed, StartedAt: timeFromUnixNano(w.StartedAt), StartedAtSource: w.StartedAtSource,
		StartedAtDegraded: w.StartedAtDegraded, BytesAccepted: w.BytesAccepted, LastByteAccepted: timeFromUnixNano(w.LastByteAccepted), LastObservationEnd: timeFromUnixNano(w.LastObservationEnd),
		OpenObservations: w.OpenObservations, RealtimeConnectionAlive: w.RealtimeConnectionAlive, RequestCount: w.RequestCount, RoutesOverflowed: w.RoutesOverflowed,
		ViewerIPs: w.ViewerIPs, ViewerIPsOverflowed: w.ViewerIPsOverflowed, DeviceIDs: w.DeviceIDs, DeviceIDsOverflowed: w.DeviceIDsOverflowed,
		UserAgents: w.UserAgents, UserAgentsOverflowed: w.UserAgentsOverflowed, TokenIssuedAtsOverflowed: w.TokenIssuedAtsOverflowed,
		TokenIssuedAtSources: w.TokenIssuedAtSources, Outcomes: w.Outcomes, HasIdentityConflict: w.HasIdentityConflict,
		IdentityConflictsOverflowed: w.IdentityConflictsOverflowed, ClientVariantsOverflowed: w.ClientVariantsOverflowed,
		TransportsOverflowed: w.TransportsOverflowed}
	for _, route := range w.Routes {
		v.Routes = append(v.Routes, RouteActivityView{Method: route.Method, Pattern: route.Pattern, Role: route.Role, Class: route.Class, CapRelevant: route.CapRelevant, Open: route.Open, Requests: route.Requests, BytesAccepted: route.BytesAccepted, LastByteAccepted: timeFromUnixNano(route.LastByteAccepted), LastObservationEnd: timeFromUnixNano(route.LastObservationEnd)})
	}
	for _, client := range w.ClientVariants {
		v.ClientVariants = append(v.ClientVariants, ClientVariant(client))
	}
	for _, transport := range w.Transports {
		v.Transports = append(v.Transports, Transport(transport))
	}
	for _, issued := range w.TokenIssuedAts {
		v.TokenIssuedAts = append(v.TokenIssuedAts, timeFromUnixNano(issued))
	}
	for _, conflict := range w.IdentityConflicts {
		v.IdentityConflicts = append(v.IdentityConflicts, IdentityConflict{Field: conflict.Field, Existing: conflict.Existing, Offered: conflict.Offered, ObservedAt: timeFromUnixNano(conflict.ObservedAt)})
	}
	return v, nil
}

func validateSessionWire(w wireSession, stringLimit int) error {
	if err := validateSessionText(w, stringLimit); err != nil {
		return err
	}
	if w.MediaFileID < 0 || w.BytesAccepted < 0 || w.OpenObservations < 0 || w.RequestCount < 0 {
		return errors.New("negative session counter")
	}
	lengths := []int{len(w.MediaFileIDs), len(w.PlayMethods), len(w.Routes), len(w.ViewerIPs), len(w.DeviceIDs), len(w.ClientVariants), len(w.Transports), len(w.UserAgents), len(w.TokenIssuedAts), len(w.IdentityConflicts)}
	for _, length := range lengths {
		if length > maxWireSlice {
			return errors.New("session collection too large")
		}
	}
	if len(w.TokenIssuedAtSources) > maxWireMap || len(w.Outcomes) > maxWireMap {
		return errors.New("session map too large")
	}
	for _, value := range w.MediaFileIDs {
		if value < 0 {
			return errors.New("negative media file id")
		}
	}
	for _, route := range w.Routes {
		if route.Open < 0 || route.Requests < 0 || route.BytesAccepted < 0 {
			return errors.New("negative route counter")
		}
	}
	for _, value := range w.TokenIssuedAtSources {
		if value < 0 {
			return errors.New("negative token source counter")
		}
	}
	for _, value := range w.Outcomes {
		if value < 0 {
			return errors.New("negative outcome counter")
		}
	}
	return nil
}

func encodeTransfer(value TransferView) ([]byte, error) {
	if len(value.Outcomes) > maxWireMap {
		return nil, errRecordBounds
	}
	w := wireTransfer{V: codecVersion, ID: value.ID, Subject: wireSubject{Kind: value.Subject.Kind, ID: value.Subject.ID}, ProfileID: value.ProfileID, MediaFileID: value.MediaFileID,
		Method: value.Method, Pattern: value.Pattern, Role: value.Role, StartedAt: timeToUnixNano(value.StartedAt), BytesAccepted: value.BytesAccepted, LastByteAccepted: timeToUnixNano(value.LastByteAccepted), LastObservationEnd: timeToUnixNano(value.LastObservationEnd),
		OpenObservations: value.OpenObservations, RequestCount: value.RequestCount, ViewerIP: value.ViewerIP, DeviceID: value.DeviceID,
		Client: wireClientVariant(value.Client), UserAgent: value.UserAgent, Outcomes: value.Outcomes}
	if err := validateTransferWire(w); err != nil {
		return nil, err
	}
	return marshalBounded(w, maxTransferEncodedBytes)
}

func decodeTransfer(data []byte) (TransferView, error) {
	if !validEncoded(data, maxTransferEncodedBytes) {
		return TransferView{}, errRecordBounds
	}
	var w wireTransfer
	if err := json.Unmarshal(data, &w); err != nil {
		return TransferView{}, err
	}
	if err := checkVersion(w.V); err != nil {
		return TransferView{}, err
	}
	if err := validateTransferWire(w); err != nil {
		return TransferView{}, err
	}
	if w.Outcomes == nil {
		w.Outcomes = make(map[httpstream.StreamOutcome]int64)
	}
	return TransferView{ID: w.ID, Subject: Subject{Kind: w.Subject.Kind, ID: w.Subject.ID}, ProfileID: w.ProfileID, MediaFileID: w.MediaFileID, Method: w.Method, Pattern: w.Pattern, Role: w.Role,
		StartedAt: timeFromUnixNano(w.StartedAt), BytesAccepted: w.BytesAccepted, LastByteAccepted: timeFromUnixNano(w.LastByteAccepted), LastObservationEnd: timeFromUnixNano(w.LastObservationEnd), OpenObservations: w.OpenObservations,
		RequestCount: w.RequestCount, ViewerIP: w.ViewerIP, DeviceID: w.DeviceID, Client: ClientVariant(w.Client), UserAgent: w.UserAgent, Outcomes: w.Outcomes}, nil
}

func encodeMeta(value publisherMeta) ([]byte, error) {
	value.V = codecVersion
	if err := validateMeta(value); err != nil {
		return nil, err
	}
	return marshalBounded(value, maxMetaEncodedBytes)
}

func decodeMeta(data []byte) (publisherMeta, error) {
	if !validEncoded(data, maxMetaEncodedBytes) {
		return publisherMeta{}, errRecordBounds
	}
	var value publisherMeta
	if err := json.Unmarshal(data, &value); err != nil {
		return publisherMeta{}, err
	}
	if err := checkVersion(value.V); err != nil {
		return publisherMeta{}, err
	}
	if err := validateMeta(value); err != nil {
		return publisherMeta{}, err
	}
	return value, nil
}

func validateTransferWire(w wireTransfer) error {
	if err := validateTransferText(w, maxTransferStringBytes); err != nil {
		return err
	}
	if w.MediaFileID < 0 || w.BytesAccepted < 0 || w.OpenObservations < 0 || w.RequestCount < 0 {
		return errors.New("negative transfer counter")
	}
	if len(w.Outcomes) > maxWireMap {
		return errors.New("transfer map too large")
	}
	for _, value := range w.Outcomes {
		if value < 0 {
			return errors.New("negative outcome counter")
		}
	}
	return nil
}

func wireCollectionsFit(lengths ...int) bool {
	for _, length := range lengths {
		if length > maxWireSlice {
			return false
		}
	}
	return true
}

func validEncoded(data []byte, limit int) bool {
	return len(data) <= limit && utf8.Valid(data)
}

func marshalBounded(value any, limit int) ([]byte, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, errRecordBounds
	}
	return data, nil
}

func validateMeta(value publisherMeta) error {
	if !validText(value.PublisherID, maxIdentityBytes) || !validText(value.NodeID, maxIdentityBytes) {
		return errRecordBounds
	}
	if value.DroppedObservations < 0 || value.DroppedBytes < 0 || value.UnattributedObservations < 0 || value.UnattributedBytes < 0 || value.SessionCount < 0 || value.TransferCount < 0 {
		return errors.New("negative publisher metadata counter")
	}
	if value.SessionCount > maxWireSlice || value.TransferCount > maxWireSlice {
		return errors.New("publisher count too large")
	}
	return nil
}
