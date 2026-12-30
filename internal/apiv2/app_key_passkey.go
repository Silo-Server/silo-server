package apiv2

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/appkeys"
)

// PasskeyApprovalInput adds or retires one admin approval method under
// the authority of the account's existing login session and main profile.
type PasskeyApprovalInput struct {
	RawBody []byte
	Body    struct {
		PersonKeyID string  `json:"person_key_id" minLength:"22" maxLength:"22" doc:"The current person key ID returned by this server" example:"pI6lqqa1gzi0VXBrLYp2rw"`
		Tag         string  `json:"tag" minLength:"43" maxLength:"43" doc:"Base64url of the 32-byte credential tag specific to this server, account and person key" example:"OpbjWLGZ73t2gR6wY9NWB1SM6UV_ve-WQC2UyCChz8Y"`
		Key         *string `json:"key,omitempty" minLength:"43" maxLength:"43" doc:"Base64url of the 32-byte approval signing commitment. Omit to retire this tag" example:"HCaOzET6UOXpx-G54Z3UaKsblmaDF9hbEFVcs7Tf-YE"`
	}
}

func registerPasskeyApproval(reg *Registry) {
	put := humaOp(http.MethodPut, Prefix+"/auth/keys/passkey-approval", "putPasskeyApproval", "app-keys",
		"Authorize a Silo Sync passkey to approve new devices for this administrator account, or retire it.")
	put.Description = pendingSessionRule + " An enabled administrator binds a passkey to the current person key. The same binding can be sent again. A different key for a bound tag, a retired tag, a stale person key or a seventeenth active passkey returns 409 conflict. Omitting key retires a tag without ending existing sessions. New bindings require app key sign-in and enrollment. Retirement remains available with either switch off. A demo server refuses both operations. An administrator with two-step sign-in needs a recent second step to bind a passkey (403 recent_second_factor_required, see verifySecondFactor), not to retire one." + mainProfileRule
	put.DefaultStatus = http.StatusNoContent
	put.Errors = []int{http.StatusForbidden, http.StatusConflict}
	Register(reg, withOrigins(mainProfileOnly(Operation{Operation: put, RetrySafety: RetrySafetyNaturalIdempotent,
		ServiceBacked: true, Audited: true, MaxBodyBytes: 1 << 10}), grantedRefusedSignIn), reg.putPasskeyApproval)
}

func (reg *Registry) putPasskeyApproval(ctx context.Context, in *PasskeyApprovalInput) (*struct{}, error) {
	change, err := appkeys.ParsePasskeyBinding(in.RawBody)
	if err != nil {
		return nil, validationProblem(locationBody, codeInvalid, "The person key ID, passkey tag or signing commitment is invalid.")
	}
	service := reg.appKeyEnrollment
	if change.Key == nil {
		service = reg.passkeyRetirement
	}
	svc, err := service(ctx)
	if err != nil {
		return nil, err
	}
	acting, err := reg.requireVerifiedMainProfile(ctx, svc)
	if err != nil {
		return nil, err
	}
	if err := svc.PutPasskeyApproval(ctx, claimsFrom(ctx), change, acting); err != nil {
		return nil, appKeyProblem(err)
	}
	return nil, nil
}

// passkeyRetirement answers the service with app key sign-in or enrollment
// off, so an administrator can always retire a passkey. A demo server refuses.
func (reg *Registry) passkeyRetirement(ctx context.Context) (AppKeyService, error) {
	demo, err := demoMode(ctx, reg.deps.DemoSettings)
	if err != nil {
		return nil, serviceProblem(err)
	}
	if demo {
		return nil, CapabilityProblem(StateDisabled, appKeyDomain)
	}
	return reg.appKeysWired()
}
