package nodeauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"net/http"
	"strconv"
	"time"
)

// IdentifyPath is the transcode node route that proves, to a holder of the
// node's key, that the node holding that key answers at an address: the
// server sends a fresh challenge, signed like any request to the node, and
// only the key's holder can answer with IdentifyProof. A service that merely
// answers 200 there cannot.
const IdentifyPath = "/identify"

// identifyLabel keeps identify proofs apart from every other use of a node key.
const identifyLabel = "silo node identify v1"

// SignWithKey signs req for the worker at baseURL with key, for a request to
// a node the caller found by something other than its registered URL, such
// as an address it is checking. See SignTranscode for the usual case.
func SignWithKey(req *http.Request, baseURL, key string) error {
	if key == "" {
		return ErrNoSecret
	}
	return sign(req, baseURL, key, time.Now())
}

// IdentifyProof is the node's answer to challenge for node nodeID.
func IdentifyProof(key, challenge string, nodeID int) (string, error) {
	macKey, err := derivedMACKey(identifyLabel, key)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, macKey)
	writeField(mac, []byte(challenge))
	writeField(mac, []byte(strconv.Itoa(nodeID)))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// CheckIdentifyProof reports whether proof answers challenge for node nodeID
// under key.
func CheckIdentifyProof(key, challenge string, nodeID int, proof string) bool {
	want, err := IdentifyProof(key, challenge, nodeID)
	if err != nil {
		return false
	}
	return hmac.Equal([]byte(want), []byte(proof))
}

// writeField writes b with its length first, so no two field lists hash alike.
func writeField(w interface{ Write([]byte) (int, error) }, b []byte) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(b)))
	_, _ = w.Write(n[:])
	_, _ = w.Write(b)
}
