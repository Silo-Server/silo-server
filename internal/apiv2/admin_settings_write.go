package apiv2

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

type AdminSettingsWriteService interface {
	SnapshotAdminSettings(map[string]string) handlers.AdminSettingsSnapshot
	InspectAdminSettingsSnapshot(context.Context) (handlers.AdminSettingsSnapshot, error)
	UpdateAdminSettings(context.Context, map[string]string, func(handlers.AdminSettingsSnapshot) error) (handlers.AdminSettingsUpdateResult, error)
	UpdateAdminSetting(context.Context, string, string, func(handlers.AdminSettingsSnapshot) error) (handlers.AdminSettingUpdateResult, error)
}

func (reg *Registry) adminSettingsSnapshotTag(ctx context.Context, s handlers.AdminSettingsSnapshot) (EntityTag, error) {
	if len(reg.deps.CursorSecret) == 0 {
		return EntityTag{}, unavailable("settings validator")
	}
	stored, effective := s.ValidatorValues()
	raw, err := json.Marshal(struct{ Stored, Effective map[string]string }{stored, effective})
	if err != nil {
		return EntityTag{}, err
	}
	mac := hmac.New(sha256.New, reg.deps.CursorSecret)
	_, _ = mac.Write(raw)
	return RenderETag("admin-settings:"+strconv.Itoa(claimsFrom(ctx).UserID)+":"+profileFrom(ctx)+":"+viewerScopeDigest(ctx), hex.EncodeToString(mac.Sum(nil)), 1), nil
}

type AdminSettingsUpdateInput struct {
	RawBody     []byte
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        struct {
		Values AdminSettingValues `json:"values"`
	}
}
type AdminSettingUpdateInput struct {
	RawBody     []byte
	Key         string `path:"key" minLength:"1" maxLength:"256"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        struct {
		Value string `json:"value"`
	}
}
type AdminSettingsUpdateOutput struct {
	ETag string `header:"ETag"`
	Body AdminSettingsUpdateResult
}
type AdminSettingUpdateOutput struct{ Body AdminSettingValue }
type AdminSettingValue struct {
	Key             string `json:"key"`
	Value           string `json:"value"`
	RestartRequired bool   `json:"restart_required,omitempty"`
}
type AdminSettingsUpdateResult struct {
	Values              AdminSettingValues `json:"values"`
	RestartRequired     bool               `json:"restart_required"`
	RestartRequiredKeys []string           `json:"restart_required_keys,omitempty"`
}

func (reg *Registry) settingsWriteGuard(ctx context.Context, match, none string) func(handlers.AdminSettingsSnapshot) error {
	return func(snapshot handlers.AdminSettingsSnapshot) error {
		tag, err := reg.adminSettingsSnapshotTag(ctx, snapshot)
		if err != nil {
			return err
		}
		if p := EvaluateGuardedPreconditions(match, none, tag); p != nil {
			if p.Status == 412 {
				return StaleVersionProblem(tag)
			}
			return p
		}
		return nil
	}
}
func adminSettingsWriteProblem(err error) error {
	if p, ok := errors.AsType[*Problem](err); ok {
		return p
	}
	if e, ok := errors.AsType[*handlers.APIError](err); ok && e.Status == 400 {
		if e.Field != "" {
			return NewProblem(TypeValidationFailed, validationSummary).
				WithErrors(ProblemError{Location: locationBody + "." + e.Field, Code: codeInvalid, Detail: e.Message})
		}
		if e.Code == "storage_unavailable" {
			return NewProblem(TypeValidationFailed, "Storage prerequisites could not be verified.")
		}
		return NewProblem(TypeValidationFailed, e.Message)
	}
	return adminSettingsInspectionProblem(err)
}
func registerAdminSettingsWrite(reg *Registry) {
	op := func(path, id, summary string) Operation {
		o := Operation{Operation: humaOp("PUT", Prefix+"/admin/settings"+path, id, "admin-settings", summary), Class: ClassActingAdmin, DemoRestricted: true, ServiceBacked: true, Guarded: true, RetrySafety: RetrySafetyNonRetryable}
		o.MaxBodyBytes = 1 << 20
		// Turning auth.local_password_login off without a usable
		// break-glass admin, or without a sign-in provider, is refused.
		o.Description = "Turning auth.local_password_login off while no enabled break-glass admin can sign in with a password is 409 break_glass_required, and while no OIDC or LDAP provider people can sign in with is on it is 409 sign_in_provider_required (an OpenID Connect provider counts only with server.public_url set, so clearing server.public_url while auth.local_password_login is off and it is the only provider is refused the same way). Otherwise the change applies at once; listAdminLocalPasswordOffAccounts tells beforehand which accounts lose their way in. " +
			"Turning it off while it would leave an account with Silo app keys as its only way in, or with none, is 409 last_sign_in_method, whose detail names the accounts (the blocking group of listAdminLocalPasswordOffAccounts lists them, from the same query). " +
			"Turning app keys off (auth.app_key_sign_in off, or demo.enabled on) while any account signs in only with its keys is 409 last_sign_in_method, naming them (listSignInAccountsAtRisk with app_keys_off); an account with a live, unused sign-in link it can redeem under the settings the write leaves does not block. The write judges the settings it leaves, while listSignInAccountsAtRisk fills sign_in_link_expires_at for the current ones, so for a write that turns app keys and auth.local_password_login off together a link spares only a break-glass account, whatever the list shows. Otherwise every login session a key opened ends in the same transaction as the write. " +
			"Changing server.public_url while an account would lose the only sign-in provider it can use (an OAuth provider needs the address) and has no password that signs in is 409 last_sign_in_method, naming the accounts. " +
			"While the Owner holds a live session a key opened, turning app keys off or demo mode on by anyone but the Owner is 403 permission_denied, the Owner refusal."
		o.Errors = append(o.Errors, http.StatusConflict)
		return o
	}
	Register(reg, op("", "updateAdminSettings", "Validate and merge captured settings under the existing transaction guard; prerequisite probes and runtime notifications are not replayable receipts."), func(ctx context.Context, in *AdminSettingsUpdateInput) (*AdminSettingsUpdateOutput, error) {
		if reg.deps.AdminSettingsWrite == nil {
			return nil, unavailable("administrator settings")
		}
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		var raw struct {
			Values map[string]json.RawMessage `json:"values"`
		}
		_ = json.Unmarshal(in.RawBody, &raw)
		for _, value := range raw.Values {
			if string(value) == "null" {
				return nil, NewProblem(TypeValidationFailed, "Setting values cannot be null.")
			}
		}
		out, err := reg.deps.AdminSettingsWrite.UpdateAdminSettings(ctx, in.Body.Values, reg.settingsWriteGuard(ctx, in.IfMatch, in.IfNoneMatch))
		if err != nil {
			return nil, adminSettingsWriteProblem(err)
		}
		response := &AdminSettingsUpdateOutput{Body: AdminSettingsUpdateResult{Values: out.Values, RestartRequired: out.RestartRequired, RestartRequiredKeys: out.RestartRequiredKeys}}
		if out.CommittedSnapshot != nil {
			tag, err := reg.adminSettingsSnapshotTag(ctx, *out.CommittedSnapshot)
			if err != nil {
				return nil, adminSettingsWriteProblem(err)
			}
			response.ETag = tag.String()
		}
		return response, nil
	})
	single := op("/{key}", "updateAdminSetting", "Validate and replace one setting with the established single-key validation rules and transaction guard.")
	single.GuardedReceipt = true
	Register(reg, single, func(ctx context.Context, in *AdminSettingUpdateInput) (*AdminSettingUpdateOutput, error) {
		if reg.deps.AdminSettingsWrite == nil {
			return nil, unavailable("administrator settings")
		}
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		out, err := reg.deps.AdminSettingsWrite.UpdateAdminSetting(ctx, in.Key, in.Body.Value, reg.settingsWriteGuard(ctx, in.IfMatch, in.IfNoneMatch))
		if err != nil {
			return nil, adminSettingsWriteProblem(err)
		}
		return &AdminSettingUpdateOutput{Body: AdminSettingValue{Key: out.Key, Value: out.Value, RestartRequired: out.RestartRequired}}, nil
	})
}
