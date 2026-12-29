package appkeys

import (
	"crypto/sha256"
	"encoding/json"
	"strconv"
	"strings"
)

// PasskeyBinding is the authenticated change to the current person key.
// Omitting Key retires Tag. Neither a record ID nor a credential ID is sent.
type PasskeyBinding struct {
	PersonKeyID string
	Tag         string
	Key         *PublicKey
}

func validEncodedSize(value string, size int) bool {
	raw, err := decodeB64(value)
	return err == nil && len(raw) == size
}

// ParsePasskeyBinding reads the exact field names, rejecting duplicates,
// nulls and any ambiguity between registration and retirement.
func ParsePasskeyBinding(raw []byte) (PasskeyBinding, error) {
	var b PasskeyBinding
	fields, err := objectMembers(raw)
	if err != nil || !decodeJSONString(fields["person_key_id"], &b.PersonKeyID) ||
		!validEncodedSize(b.PersonKeyID, keyIDSize) || !decodeJSONString(fields["tag"], &b.Tag) ||
		!validEncodedSize(b.Tag, sha256.Size) {
		return PasskeyBinding{}, fail(CodeBodyMalformed)
	}
	if len(fields) == 2 {
		return b, nil
	}
	var encoded string
	if len(fields) != 3 || !decodeJSONString(fields["key"], &encoded) {
		return PasskeyBinding{}, fail(CodeBodyMalformed)
	}
	key, err := ParsePublicKey(encoded)
	if err != nil || key.KeyID() == b.PersonKeyID {
		return PasskeyBinding{}, fail(CodeBodyMalformed)
	}
	b.Key = &key
	return b, nil
}

// PasskeyApproval is a second, independent proof inside a signed payload.
// Its signing key is derived from the passkey PRF, outside the account list.
type PasskeyApproval struct {
	Tag string
	sig string
}

func (p *Payload) parsePasskeyApproval(raw json.RawMessage) error {
	if p.Purpose != PurposeIntroduce && p.Purpose != PurposeSignIn {
		return fail(CodeFieldInvalid)
	}
	fields, err := objectMembers(raw)
	var proof PasskeyApproval
	if err != nil || len(fields) != 2 || !decodeJSONString(fields["tag"], &proof.Tag) ||
		!validEncodedSize(proof.Tag, sha256.Size) || !decodeJSONString(fields["sig"], &proof.sig) ||
		!validEncodedSize(proof.sig, SignatureSize) {
		return fail(CodeFieldInvalid)
	}
	p.PasskeyApproval = &proof
	return nil
}

// ApprovalSigner verifies the proof against the actual account, person key
// and device. The caller must still match its signer to a live binding under
// the account lock. An untrusted signer never authorizes a session.
func (p *Payload) ApprovalSigner(userID int, personKeyID string, device PublicKey) (PublicKey, error) {
	if p.PasskeyApproval == nil || p.ReplyKey == nil || (p.Purpose != PurposeIntroduce && p.Purpose != PurposeSignIn) {
		return PublicKey{}, fail(CodeFieldInvalid)
	}
	input := strings.Join([]string{
		Protocol + ".admin.approve", string(p.Purpose), encoding.EncodeToString([]byte(p.ServerID)),
		encoding.EncodeToString([]byte(strconv.Itoa(userID))), personKeyID, device.String(),
		encoding.EncodeToString(p.Challenge), encoding.EncodeToString(p.ReplyKey.Bytes()),
	}, ".")
	signer, ok := signatureCommitment([]byte(input), p.PasskeyApproval.sig)
	if !ok {
		return PublicKey{}, fail(CodeFieldInvalid)
	}
	return signer, nil
}
