package notifications

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type pushRelayErrorResponse struct {
	Error struct {
		Code            string `json:"code"`
		Message         string `json:"message"`
		RequestID       string `json:"request_id"`
		ProviderReason  string `json:"provider_reason"`
		DeviceAction    string `json:"device_action"`
		InvalidatedAtMS int64  `json:"invalidated_at_ms"`
	} `json:"error"`
}

// A refusal before ledger lookup settles only this request. A lost reply
// leaves even the first submission uncertain. A ledger answer applies to the
// whole attempt, including any earlier POST whose response was lost.
type relayEvidence uint8

const (
	relayNoLedgerAnswer relayEvidence = iota
	relayReplayStopped
	relayNotDispatched
	relayAdmissionLimited
	relayDispatchUncertain
	relayLedgerAnswer
)

type pushSendResult struct {
	claimUnavailable bool
	evidence         relayEvidence
	OK               bool
	HTTPStatus       int
	retryAfter       string
	RelayRequestID   string
	UpstreamReason   string
	relayErrorCode   string // original reason when delivery_unknown replaces it
	Message          string
	deviceResult     *pushDeviceResult
}

func uncertainSend() pushSendResult {
	return pushSendResult{HTTPStatus: http.StatusConflict, UpstreamReason: relayCodeDeliveryUnknown, Message: relayCodeDeliveryUnknown}
}

// The last refusal explains why replay stopped. Keep its actual HTTP status
// and request ID, but never treat it as a result for the registration.
func (result pushSendResult) asDeliveryUnknown() pushSendResult {
	if result.UpstreamReason != "" && result.UpstreamReason != relayCodeDeliveryUnknown {
		result.relayErrorCode = result.UpstreamReason
		result.Message = strings.TrimSpace(result.UpstreamReason + " " + result.Message)
	}
	result.UpstreamReason = relayCodeDeliveryUnknown
	result.deviceResult = nil
	return result
}

// These are the ledger answers that can appear on a retrying attempt.
func retryableProviderRefusal(status int, code string) bool {
	return (status == http.StatusTooManyRequests && code == "upstream_rate_limited") ||
		(status == http.StatusBadGateway && code == "upstream_auth_error") ||
		(status == http.StatusServiceUnavailable && code == "upstream_unavailable")
}

func relayAdmissionRefusal(status int, code string) bool {
	return status == http.StatusTooManyRequests && (code == "ingress_rate_limited" ||
		code == "deployment_rate_limited" || code == "device_rate_limited")
}

// The claim carries the previous result. Binding clears the durable copy
// before another POST, so a crash cannot leave an old refusal as proof
// that the new submission failed.
func (a PushDeliveryAttempt) priorRelayResult() pushSendResult {
	var result pushSendResult
	if a.relayOwner == nil || *a.relayOwner == "" {
		return result
	}
	if a.UpstreamStatus != nil {
		result.HTTPStatus = *a.UpstreamStatus
	}
	if a.UpstreamReason != nil {
		result.UpstreamReason = *a.UpstreamReason
	}
	if a.RelayRequestID != nil {
		result.RelayRequestID = *a.RelayRequestID
	}
	if a.FailureMessage != nil {
		result.Message = *a.FailureMessage
	}
	if retryableProviderRefusal(result.HTTPStatus, result.UpstreamReason) {
		result.evidence = relayLedgerAnswer
	}
	return result
}

// A local stop settles no earlier POST. The saved reply may already fill
// the message column, so the caller logs the stop reason separately.
func (a PushDeliveryAttempt) stoppedReplay(message string) pushSendResult {
	last := a.priorRelayResult()
	if last.evidence == relayLedgerAnswer {
		return last
	}
	last.relayErrorCode = last.UpstreamReason
	last.UpstreamReason = relayCodeDeliveryUnknown
	if last.Message == "" {
		last.Message = message
	}
	return last
}

// The relay can reject a request before it reaches the deployment object.
// Only specific status and error code pairs identify a ledger response.
func relaySendFailure(resp *http.Response, device *PushDevice) pushSendResult {
	var parsed pushRelayErrorResponse
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil || json.Unmarshal(data, &parsed) != nil {
		parsed = pushRelayErrorResponse{}
	}
	code := parsed.Error.Code
	if code == "" {
		code = fmt.Sprintf("http_%d", resp.StatusCode)
	}
	message := parsed.Error.Message
	if message == "" {
		message = http.StatusText(resp.StatusCode)
	}
	if message == "" {
		message = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	result := pushSendResult{
		HTTPStatus:     resp.StatusCode,
		retryAfter:     resp.Header.Get("Retry-After"),
		RelayRequestID: parsed.Error.RequestID,
		UpstreamReason: code,
		Message:        strings.TrimSpace(message),
	}
	// Only the relay's provider rejection for this platform describes a
	// failed delivery to this registration. Limits and outages do not.
	rejected := "apns_rejected"
	if device.Platform == PushPlatformAndroid {
		rejected = "fcm_rejected"
	}
	switch {
	case resp.StatusCode == http.StatusUnprocessableEntity && code == rejected:
		result.evidence = relayLedgerAnswer
		result.deviceResult = &pushDeviceResult{device: device, code: code, disable: shouldRetireDevice(device, resp.StatusCode, parsed)}
	case resp.StatusCode == http.StatusConflict && code == relayCodeDeliveryUnknown,
		retryableProviderRefusal(resp.StatusCode, code):
		result.evidence = relayLedgerAnswer
	case relayAdmissionRefusal(resp.StatusCode, code):
		result.evidence = relayAdmissionLimited
	case resp.StatusCode == http.StatusUnauthorized, relayRecordedOtherTarget(result):
		result.evidence = relayNotDispatched
	case resp.StatusCode == http.StatusRequestTimeout, resp.StatusCode == http.StatusTooEarly, resp.StatusCode >= 500:
		result.evidence = relayDispatchUncertain
	default:
		result.evidence = relayNoLedgerAnswer
	}
	return result
}
