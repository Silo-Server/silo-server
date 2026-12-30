package apiv2

import (
	"context"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
)

const (
	fakePINRequestID     = "6f1c2a1e-8d3b-4f0e-9a7c-2b5d8e1f3a4c"
	fakePINRequestDoneID = "0b9e4d72-51c6-4a38-8f2d-7c1a6e3b5d90"
	fakePINRequestCode   = "Zmh6rfhivXdsj8GLjp-OIAiXFIVu4jOzkCpZHQ1fKSU"
	fakePINLockedPIN     = "9999"
)

// fakePINRequests holds one waiting and one approved request of account 1.
// The PIN is 1234.
type fakePINRequests struct{}

func (fakePINRequests) expiry() time.Time { return fixedTime().Add(5 * time.Minute) }

func (f fakePINRequests) Start(_ context.Context, in auth.PINRequestStartInput) (*auth.PINRequestStart, error) {
	if in.ProfileID != "p-locked" {
		return nil, auth.ErrPINRequestNoProfile
	}
	return &auth.PINRequestStart{ID: fakePINRequestID, Code: fakePINRequestCode, VerificationURI: "https://silo.example.test/unlock#" + fakePINRequestCode,
		ExpiresAt: f.expiry(), ExpiresIn: 300, PollAfter: 2}, nil
}

func (f fakePINRequests) Poll(_ context.Context, _ int, _, id string) (*auth.PINRequestPoll, error) {
	switch id {
	case fakePINRequestID:
		return &auth.PINRequestPoll{Status: auth.PINRequestStatusPending, ExpiresAt: f.expiry(), PollAfter: 2}, nil
	case fakePINRequestDoneID:
		return &auth.PINRequestPoll{Status: auth.PINRequestStatusApproved, ExpiresAt: f.expiry(), PollAfter: 2,
			ProfileToken: "pvt_5f3a9c1e7b2d4e8fa0c6", ProfileTokenExpiresAt: fixedTime().Add(12 * time.Hour)}, nil
	}
	return nil, auth.ErrPINRequestNotFound
}

func (fakePINRequests) Cancel(_ context.Context, _ int, _, id string) error {
	if id != fakePINRequestID {
		return auth.ErrPINRequestNotFound
	}
	return nil
}

func (f fakePINRequests) Summary(_ context.Context, _ int, id string) (*auth.PINRequestSummary, error) {
	if id != fakePINRequestID {
		return nil, auth.ErrPINRequestNotFound
	}
	return &auth.PINRequestSummary{Status: auth.PINRequestStatusPending, ProfileName: "Alex", DeviceName: "Living room TV",
		DevicePlatform: "tvos", ExpiresAt: f.expiry()}, nil
}

func (f fakePINRequests) Lookup(ctx context.Context, code string) (*auth.PINRequestSummary, error) {
	if code != fakePINRequestCode {
		return nil, auth.ErrPINRequestNotFound
	}
	return f.Summary(ctx, 1, fakePINRequestID)
}

func (fakePINRequests) VerifyForAccount(_ context.Context, _ int, id, pin string) (*auth.PINRequestVerification, error) {
	switch {
	case id != fakePINRequestID:
		return nil, auth.ErrPINRequestNotFound
	case pin == fakePINLockedPIN:
		return nil, handlers.PINLockedError(4 * time.Minute)
	case pin == "1234":
		return &auth.PINRequestVerification{Valid: true, Status: auth.PINRequestStatusApproved}, nil
	}
	return &auth.PINRequestVerification{Status: auth.PINRequestStatusPending}, nil
}

func (f fakePINRequests) VerifyByCode(ctx context.Context, code, pin string) (*auth.PINRequestVerification, error) {
	if code != fakePINRequestCode {
		return nil, auth.ErrPINRequestNotFound
	}
	return f.VerifyForAccount(ctx, 1, fakePINRequestID, pin)
}

// pinRequestFixtureCases covers entering a profile's PIN on a phone, from
// the waiting device, a signed-in phone and the public page.
func pinRequestFixtureCases() []fixtureCase {
	const (
		base    = "/api/v2/pin-requests"
		waiting = base + "/" + fakePINRequestID
		problem = "#/components/schemas/Problem"
		summary = "#/components/schemas/PINRequestSummary"
		check   = "#/components/schemas/PINRequestCheck"
		state   = "#/components/schemas/PINRequestState"
		unknown = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	)
	headers := []string{"Content-Type", "Cache-Control"}
	return []fixtureCase{
		{name: "pin_request_capability_ok", operationID: "getPINRequestCapability",
			scenario: "The server supports entering a profile's PIN on a phone.",
			method:   http.MethodGet, path: base + "/capability",
			status: http.StatusOK, assertHeaders: headers, schema: "#/components/schemas/PINRequestCapability"},
		{name: "start_pin_request_ok", operationID: "startPINRequest",
			scenario: "A TV at a locked profile's PIN prompt opens a request and shows verification_uri as a QR code.",
			method:   http.MethodPost, path: base, headers: bearer(memberToken),
			body:   `{"profile_id":"p-locked","device_name":"Living room TV","device_platform":"tvos"}`,
			status: http.StatusCreated, assertHeaders: headers, schema: "#/components/schemas/PINRequestStarted"},
		{name: "start_pin_request_no_pin", operationID: "startPINRequest",
			scenario: "The profile has no PIN, or is not on the account.",
			method:   http.MethodPost, path: base, headers: bearer(memberToken), body: `{"profile_id":"p-owner"}`,
			status: http.StatusNotFound, assertHeaders: headers, schema: problem},
		{name: "start_pin_request_api_key_forbidden", operationID: "startPINRequest",
			scenario: "An API key cannot open a request; it needs a login session.",
			method:   http.MethodPost, path: base, headers: bearer(apiKeyToken), body: `{"profile_id":"p-locked"}`,
			status: http.StatusForbidden, assertHeaders: headers, schema: problem},
		{name: "poll_pin_request_pending", operationID: "pollPINRequest",
			scenario: "The TV polls while nobody has entered the PIN yet.",
			method:   http.MethodGet, path: waiting, headers: bearer(memberToken),
			status: http.StatusOK, assertHeaders: headers, schema: state},
		{name: "poll_pin_request_approved", operationID: "pollPINRequest",
			scenario: "The PIN was entered on the phone: the TV gets the X-Profile-Token that opens the profile in its own session.",
			method:   http.MethodGet, path: base + "/" + fakePINRequestDoneID, headers: bearer(memberToken),
			status: http.StatusOK, assertHeaders: headers, schema: state},
		{name: "cancel_pin_request_ok", operationID: "cancelPINRequest",
			scenario: "The TV closes its PIN prompt and withdraws the request.",
			method:   http.MethodDelete, path: waiting, headers: bearer(memberToken),
			status: http.StatusNoContent, assertHeaders: []string{"Cache-Control"}},
		{name: "get_pin_request_summary_ok", operationID: "getPINRequestSummary",
			scenario: "A phone signed in to the same account describes the TV it found nearby.",
			method:   http.MethodGet, path: waiting + "/summary", headers: bearer(memberToken),
			status: http.StatusOK, assertHeaders: headers, schema: summary},
		{name: "verify_pin_request_ok", operationID: "verifyPINRequest",
			scenario: "A signed-in phone enters the right PIN. The TV collects the token; this answer has none.",
			method:   http.MethodPost, path: waiting + "/verify", headers: bearer(memberToken), body: `{"pin":"1234"}`,
			status: http.StatusOK, assertHeaders: headers, schema: check},
		{name: "lookup_pin_request_ok", operationID: "lookupPINRequest",
			scenario: "The page a scanned QR code opens shows which profile and device the PIN is for, without signing in.",
			method:   http.MethodPost, path: base + "/lookup", body: `{"code":"` + fakePINRequestCode + `"}`,
			status: http.StatusOK, assertHeaders: headers, schema: summary},
		{name: "lookup_pin_request_not_found", operationID: "lookupPINRequest",
			scenario: "The code is unknown, was replaced by a newer one, or its request ended; the answer does not say which.",
			method:   http.MethodPost, path: base + "/lookup", body: `{"code":"` + unknown + `"}`,
			status: http.StatusNotFound, assertHeaders: headers, schema: problem},
		{name: "verify_pin_request_by_code_ok", operationID: "verifyPINRequestByCode",
			scenario: "The right PIN is entered on the public page, without signing in.",
			method:   http.MethodPost, path: base + "/verify", body: `{"code":"` + fakePINRequestCode + `","pin":"1234"}`,
			status: http.StatusOK, assertHeaders: headers, schema: check},
		{name: "verify_pin_request_by_code_wrong", operationID: "verifyPINRequestByCode",
			scenario: "A wrong PIN is not an error: valid is false and the request still waits.",
			method:   http.MethodPost, path: base + "/verify", body: `{"code":"` + fakePINRequestCode + `","pin":"0000"}`,
			status: http.StatusOK, assertHeaders: headers, schema: check},
		{name: "verify_pin_request_by_code_locked", operationID: "verifyPINRequestByCode",
			scenario: "Too many wrong PINs locked the profile; Retry-After says for how long.",
			method:   http.MethodPost, path: base + "/verify", body: `{"code":"` + fakePINRequestCode + `","pin":"` + fakePINLockedPIN + `"}`,
			status: http.StatusTooManyRequests, assertHeaders: []string{"Content-Type", "Cache-Control", "Retry-After"}, schema: problem},
	}
}
