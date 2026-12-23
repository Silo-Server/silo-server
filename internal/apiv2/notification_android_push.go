package apiv2

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/notifications"
)

type OrderedAndroidPushService interface {
	OrderedAndroidPushAvailable() bool
	ApplyAndroidPush(context.Context, notifications.AndroidPushCommand) (notifications.AndroidPushReceipt, error)
}
type AndroidPushAuthority struct {
	InstallationKey string `header:"X-Push-Installation-Key" required:"true" minLength:"43" maxLength:"43" doc:"Secret 32-byte base64url installation credential. Persist privately; never rotate on retry or account switch."`
	Generation      string `header:"X-Push-Generation" required:"true" maxLength:"19" doc:"Positive decimal int64, persisted and incremented for each new installation intent across account/profile switches. Reuse exactly after uncertainty."`
}
type AndroidPushRegistrationBody struct {
	DeviceID string `json:"device_id" minLength:"1" maxLength:"128"`
	Platform string `json:"platform" enum:"android"`
	Token    string `json:"token" minLength:"64" maxLength:"512" writeOnly:"true"`
	PushMode string `json:"push_mode,omitempty" enum:"off,in_app_only,private_push"`
}
type AndroidPushRegistrationInput struct {
	AndroidPushAuthority
	Body AndroidPushRegistrationBody
}
type AndroidPushRemovalInput struct {
	AndroidPushAuthority
	DeviceID string `path:"device_id"`
}
type AndroidPushRegistrationReceipt struct {
	Generation     ID     `json:"generation"`
	RegistrationID ID     `json:"registration_id"`
	ServerDeviceID ID     `json:"server_device_id"`
	PushMode       string `json:"push_mode"`
	ServerID       string `json:"server_id,omitempty" doc:"This deployment's identity, the server_id getServerIdentity reports. Key this registration's push credentials by it and the registering profile: pushes name both. Absent when unavailable." example:"3f2a9d5e-6b1c-4c7e-9a0d-2f4b8c1e7a35"`
}
type AndroidPushRegistrationOutput struct {
	Body AndroidPushRegistrationReceipt
}

// AndroidPushRetirementService stops delivery to an Android installation on
// the authority of its installation key alone.
type AndroidPushRetirementService interface {
	AndroidPushRetirementAvailable() bool
	RetireAndroidPush(context.Context, notifications.AndroidPushRetirement) (notifications.AndroidPushReceipt, error)
}
type AndroidPushRetirementReceipt struct {
	Generation ID   `json:"generation" doc:"The retirement's generation, which is now the installation's newest intent."`
	Removed    bool `json:"removed" doc:"Always true: the server delivers nothing to this installation until it registers again with a higher generation."`
}
type AndroidPushRetirementOutput struct{ Body AndroidPushRetirementReceipt }

// AndroidPushResetService clears an Android installation for the account that
// owns it, so a reinstalled app with a new installation key can register.
type AndroidPushResetService interface {
	AndroidPushResetAvailable() bool
	ResetAndroidPushInstallation(context.Context, notifications.AndroidPushReset) (bool, error)
}
type AndroidPushResetInput struct {
	InstallationKey string `header:"X-Push-Installation-Key" required:"true" minLength:"43" maxLength:"43" doc:"The caller's current installation key, the one its next registration will send. An installation already bound to it is left alone, so a retried reset cannot undo the registration that followed it."`
	DeviceID        string `path:"device_id" minLength:"1" maxLength:"128"`
}
type AndroidPushResetReceipt struct {
	Reset bool `json:"reset" doc:"True when the server cleared the installation's binding and its Android push registrations, or replaced the key of an earlier reset that no registration has followed. False when there was nothing to clear: no ordered record for this device_id, or one already bound to, or reset with, the sent key, whose generation order still applies. After a cleared or absent record, the next registration with that key binds at any positive generation, unless a retirement reached the cleared record first and fenced older generations."`
}
type AndroidPushResetOutput struct{ Body AndroidPushResetReceipt }
type AndroidPushRegistrationCapability struct {
	Capability
	RegistrationAvailable      bool     `json:"registration_available" doc:"Local ordered registration storage is configured; does not assert provider delivery availability."`
	Platforms                  []string `json:"platforms"`
	BindsLoginSession          bool     `json:"binds_login_session" doc:"A registration applied at a new generation records the calling login session, and push to it stops when that session ends. A replay of the current generation records nothing, so an older registration binds only at a newer generation."`
	InstallationResetAvailable bool     `json:"installation_reset_available,omitempty" doc:"resetPushDeviceInstallation is served: after a push_installation_key_mismatch refusal the app can reset its own installation and register again. Absent means false."`
}
type AndroidPushRegistrationCapabilityOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         AndroidPushRegistrationCapability
}

// nativePushOtherAppRule describes the native push writes for a session
// another app opened. A registration that has no ordered record yet (a legacy
// Android one, or an installation after a reset) is bound only to the account
// and device id, and a reset needs no proof of the stored installation key, so
// such a session could remove or take over the person's other devices'
// registrations. Its own app can receive nothing through them: the Apple topic
// and the Android relay are the first-party apps'.
const nativePushOtherAppRule = "A login session opened by another app the person allowed (its app key was enrolled through a grant) " +
	"is refused with 403 permission_denied before anything is read or written: a registration is bound only to the account and device id " +
	"until it has an ordered record, and a reset needs no installation key, so the session could remove or take over another device's. " +
	"A session the person's own app key opened, and one opened by device sign-in, are not refused."

func orderedPushProblem(err error) error {
	switch {
	case errors.Is(err, notifications.ErrPushInstallationKeyMismatch):
		return NewProblem(TypePushInstallationKeyMismatch, "This device's push installation is bound to another installation key.")
	case errors.Is(err, notifications.ErrPushGenerationConflict), errors.Is(err, notifications.ErrPushLegacyWriter):
		return NewProblem(TypeConflict, "The installation generation, current owner, or bootstrap ownership conflicts. Do not rebase an uncertain command.")
	case errors.Is(err, notifications.ErrPushInstallationProof):
		return NewProblem(TypePermissionDenied, "The installation credential is invalid.")
	case errors.Is(err, notifications.ErrPushDeviceInvalid), errors.Is(err, notifications.ErrPushDeviceUnsupported):
		return NewProblem(TypeValidationFailed, "Invalid Android push registration.")
	case errors.Is(err, notifications.ErrPushDeviceUnavailable):
		return unavailable("ordered Android push registration")
	default:
		return serviceProblem(err)
	}
}
func (reg *Registry) androidPushCommand(ctx context.Context, authority AndroidPushAuthority, device string) (notifications.AndroidPushCommand, error) {
	if reg.deps.OrderedAndroidPush == nil || !reg.deps.OrderedAndroidPush.OrderedAndroidPushAvailable() {
		return notifications.AndroidPushCommand{}, unavailable("ordered Android push registration")
	}
	user, profile, p := viewerIdentity(ctx)
	if p != nil {
		return notifications.AndroidPushCommand{}, p
	}
	generation, err := pushGeneration(authority.Generation)
	if err != nil {
		return notifications.AndroidPushCommand{}, err
	}
	return notifications.AndroidPushCommand{UserID: user, ProfileID: profile, DeviceID: device, InstallationKey: authority.InstallationKey, Generation: generation, LoginSessionID: claimsFrom(ctx).SessionID}, nil
}
func registerOrderedAndroidPush(reg *Registry) {
	capOp := notificationOperation(http.MethodGet, "/push/devices/capabilities", "getPushRegistrationCapabilities")
	capOp.Summary = "Describe ordered registration support separately from push delivery availability."
	Register(reg, withOrigins(capOp, grantedCapability), func(context.Context, *CapabilityInput) (*AndroidPushRegistrationCapabilityOutput, error) {
		return &AndroidPushRegistrationCapabilityOutput{Body: AndroidPushRegistrationCapability{RegistrationAvailable: reg.deps.OrderedAndroidPush != nil && reg.deps.OrderedAndroidPush.OrderedAndroidPushAvailable(), Platforms: []string{notifications.PushPlatformAndroid}, BindsLoginSession: true, InstallationResetAvailable: reg.deps.AndroidPushReset != nil && reg.deps.AndroidPushReset.AndroidPushResetAvailable()}}, nil
	})
	op := notificationOperation(http.MethodPost, "/push/devices", "registerPushDevice")
	op.Summary = "Apply one ordered Android installation registration intent. Replay only the exact persisted generation, credential and payload; never advance a generation to retry uncertainty."
	op.RetrySafety = RetrySafetyDomainIdentity
	op.Errors = []int{409}
	op.MaxBodyBytes = 4096
	op.Description = nativePushOtherAppRule
	Register(reg, withOrigins(op, grantedRefusedOtherDevice), func(ctx context.Context, in *AndroidPushRegistrationInput) (*AndroidPushRegistrationOutput, error) {
		cmd, err := reg.androidPushCommand(ctx, in.AndroidPushAuthority, in.Body.DeviceID)
		if err != nil {
			return nil, err
		}
		cmd.Token, cmd.PushMode = in.Body.Token, in.Body.PushMode
		result, err := reg.deps.OrderedAndroidPush.ApplyAndroidPush(ctx, cmd)
		if err != nil {
			return nil, orderedPushProblem(err)
		}
		return &AndroidPushRegistrationOutput{Body: AndroidPushRegistrationReceipt{Generation: ID(strconv.FormatInt(result.Generation, 10)), RegistrationID: ID(result.RegistrationID), ServerDeviceID: ID(result.ServerDeviceID), PushMode: result.PushMode, ServerID: reg.knownServerID(ctx)}}, nil
	})
	remove := notificationOperation(http.MethodDelete, "/push/devices/{device_id}", "unregisterPushDevice")
	remove.Summary = "Apply an ordered removal for the installation's current account/profile. Tombstones prevent stale registration replay."
	remove.RetrySafety = RetrySafetyDomainIdentity
	remove.DefaultStatus = http.StatusNoContent
	remove.Errors = []int{409}
	remove.Description = nativePushOtherAppRule
	Register(reg, withOrigins(remove, grantedRefusedOtherDevice), func(ctx context.Context, in *AndroidPushRemovalInput) (*struct{}, error) {
		cmd, err := reg.androidPushCommand(ctx, in.AndroidPushAuthority, in.DeviceID)
		if err != nil {
			return nil, err
		}
		cmd.Remove = true
		if _, err = reg.deps.OrderedAndroidPush.ApplyAndroidPush(ctx, cmd); err != nil {
			return nil, orderedPushProblem(err)
		}
		return &struct{}{}, nil
	})
	retire := Operation{Operation: humaOp(http.MethodPost, Prefix+"/notifications/push/devices/{device_id}/retire", "retirePushDevice", "notifications", "Stop delivery to an Android installation without a login session, proved by its installation key. Send it after removing this server or signing out, when the login is already gone."), Class: ClassPublic, ServiceBacked: true, RetrySafety: RetrySafetyDomainIdentity, RateLimitBucket: bucketAndroidPushRetire}
	retire.Errors = []int{http.StatusForbidden, http.StatusConflict, http.StatusTooManyRequests}
	Register(reg, retire, func(ctx context.Context, in *AndroidPushRemovalInput) (*AndroidPushRetirementOutput, error) {
		if reg.deps.AndroidPushRetirement == nil || !reg.deps.AndroidPushRetirement.AndroidPushRetirementAvailable() {
			return nil, unavailable("Android push retirement")
		}
		generation, err := pushGeneration(in.Generation)
		if err != nil {
			return nil, err
		}
		receipt, err := reg.deps.AndroidPushRetirement.RetireAndroidPush(ctx, notifications.AndroidPushRetirement{DeviceID: in.DeviceID, InstallationKey: in.InstallationKey, Generation: generation})
		if err != nil {
			return nil, orderedPushProblem(err)
		}
		return &AndroidPushRetirementOutput{Body: AndroidPushRetirementReceipt{Generation: ID(strconv.FormatInt(receipt.Generation, 10)), Removed: receipt.Removed}}, nil
	})
	reset := notificationOperation(http.MethodPost, "/push/devices/{device_id}/reset", "resetPushDeviceInstallation")
	reset.Summary = "Clear this account's Android installation for a device_id so an app that lost its installation key, as after a reinstall or cleared storage, can register again from any generation."
	reset.RetrySafety = RetrySafetyDomainIdentity
	reset.Errors = []int{http.StatusForbidden}
	reset.Description = nativePushOtherAppRule
	Register(reg, withOrigins(reset, grantedRefusedOtherDevice), func(ctx context.Context, in *AndroidPushResetInput) (*AndroidPushResetOutput, error) {
		if reg.deps.AndroidPushReset == nil || !reg.deps.AndroidPushReset.AndroidPushResetAvailable() {
			return nil, unavailable("Android push installation reset")
		}
		claims, p := currentLoginSession(ctx)
		if p != nil {
			return nil, p
		}
		done, err := reg.deps.AndroidPushReset.ResetAndroidPushInstallation(ctx, notifications.AndroidPushReset{UserID: claims.UserID, DeviceID: in.DeviceID, InstallationKey: in.InstallationKey})
		if err != nil {
			return nil, orderedPushProblem(err)
		}
		return &AndroidPushResetOutput{Body: AndroidPushResetReceipt{Reset: done}}, nil
	})
}

// bucketAndroidPushRetire names the per-IP budget for session-less retirement.
// The 256-bit installation key is the guard; the budget is anti-probe hygiene.
const bucketAndroidPushRetire = "android_push_retire"

func (c AndroidPushRegistrationCapability) capabilityState() string {
	return configuredCapabilityState(c.RegistrationAvailable)
}
