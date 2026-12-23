package notifications

import (
	"context"
	"crypto/hmac"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/jackc/pgx/v5"
)

// ErrPushInstallationKeyMismatch refuses a registration by the account that
// owns the installation when the key differs from the stored one, as after an
// app reinstall. It is still an installation-proof failure; the owner can
// recover with ResetApplePushInstallation or ResetAndroidPushInstallation.
// Another account's mismatch stays the plain ErrPushInstallationProof so the
// refusal reveals no foreign ownership.
var ErrPushInstallationKeyMismatch = fmt.Errorf("%w: the installation is bound to another key", ErrPushInstallationProof)

type ApplePushCommand struct {
	UserID          int
	ProfileID       string
	InstallationKey string
	Generation      int64
	ApplePushRegistrationInput
}

// ApplePushReceipt describes the last accepted intent and current referenced
// row. Missing/disabled rows never become enabled merely to renew credentials.
type ApplePushReceipt struct {
	Generation     int64
	RegistrationID string
	ServerDeviceID string
	PushMode       string
	Enabled        bool
	Removed        bool
}
type orderedApplePushStore interface {
	ApplyApplePush(context.Context, ApplePushCommand, *secret.Cipher) (ApplePushReceipt, error)
}

func (s *PushDeviceService) ApplyApplePush(ctx context.Context, cmd ApplePushCommand) (ApplePushReceipt, error) {
	if !s.Available() {
		return ApplePushReceipt{}, ErrPushDeviceUnavailable
	}
	store, ok := s.store.(orderedApplePushStore)
	if !ok {
		return ApplePushReceipt{}, ErrPushDeviceUnavailable
	}
	return store.ApplyApplePush(ctx, cmd, s.cipher)
}
func validateApplePushCommand(cmd ApplePushCommand) (ApplePushDeviceRegistration, error) {
	if cmd.UserID <= 0 || strings.TrimSpace(cmd.ProfileID) == "" || cmd.Generation <= 0 || cmd.DeviceID != strings.TrimSpace(cmd.DeviceID) {
		return ApplePushDeviceRegistration{}, ErrPushDeviceInvalid
	}
	if !validInstallationKey(cmd.InstallationKey) {
		return ApplePushDeviceRegistration{}, ErrPushInstallationProof
	}
	registration, err := normalizeApplePushRegistration(cmd.ApplePushRegistrationInput)
	if err != nil {
		return registration, err
	}
	registration.UserID, registration.ProfileID = cmd.UserID, cmd.ProfileID
	return registration, nil
}

// validInstallationKey accepts only the canonical unpadded base64url form of a
// 32-byte secret, so one key has exactly one accepted spelling.
func validInstallationKey(value string) bool {
	key, err := base64.RawURLEncoding.DecodeString(value)
	return err == nil && len(key) == 32 && base64.RawURLEncoding.EncodeToString(key) == value
}

func lockApplePushInstallation(ctx context.Context, tx pgx.Tx, device string) (int64, error) {
	if _, err := tx.Exec(ctx, `INSERT INTO apple_push_installations(device_id) VALUES($1) ON CONFLICT DO NOTHING`, device); err != nil {
		return 0, err
	}
	var generation int64
	err := tx.QueryRow(ctx, `SELECT generation FROM apple_push_installations WHERE device_id=$1 FOR UPDATE`, device).Scan(&generation)
	return generation, err
}

// ApplyApplePush commits each newer APNs intent and row replacement atomically.
// Exact replay preserves provider outcomes and does not resurrect a deleted row.
func (r *PushDeviceRepository) ApplyApplePush(ctx context.Context, cmd ApplePushCommand, cipher *secret.Cipher) (ApplePushReceipt, error) {
	return r.ApplyApplePushAndFinalize(ctx, cmd, cipher, nil)
}

// ApplyApplePushAndFinalize invokes finalize while installation and device locks
// are held. It must not perform external delivery or publish a result before
// this method successfully commits. An error rolls back the registration.
func (r *PushDeviceRepository) ApplyApplePushAndFinalize(ctx context.Context, cmd ApplePushCommand, cipher *secret.Cipher, finalize func(ApplePushReceipt) error) (ApplePushReceipt, error) {
	var result ApplePushReceipt
	if r == nil || r.pool == nil || cipher == nil {
		return result, ErrPushDeviceUnavailable
	}
	registration, err := validateApplePushCommand(cmd)
	if err != nil {
		return result, err
	}
	payload, _ := json.Marshal(struct {
		User                                         int
		Profile, TokenHash, Environment, Topic, Mode string
	}{registration.UserID, registration.ProfileID, apnsTokenHash(registration.APNsToken), registration.APNsEnvironment, registration.APNsTopic, registration.PushMode})
	intent, keyHash := pushDigest(payload), pushDigest([]byte(cmd.InstallationKey))
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	generation, err := lockApplePushInstallation(ctx, tx, registration.DeviceID)
	if err != nil {
		return result, err
	}
	var storedKey, storedIntent string
	var storedUser int
	err = tx.QueryRow(ctx, `SELECT installation_key_hash,intent_hash,generation,registration_id,server_device_id,push_mode,user_id FROM apple_push_installations WHERE device_id=$1`, registration.DeviceID).Scan(&storedKey, &storedIntent, &result.Generation, &result.RegistrationID, &result.ServerDeviceID, &result.PushMode, &storedUser)
	if err != nil {
		return result, err
	}
	if generation > 0 {
		if !hmac.Equal([]byte(storedKey), []byte(keyHash)) {
			if storedUser == cmd.UserID {
				return ApplePushReceipt{}, ErrPushInstallationKeyMismatch
			}
			return ApplePushReceipt{}, ErrPushInstallationProof
		}
		if cmd.Generation < generation || (cmd.Generation == generation && intent != storedIntent) {
			return ApplePushReceipt{}, ErrPushGenerationConflict
		}
		if cmd.Generation == generation {
			// Read the current row under lock. Provider failure or profile cleanup
			// can disable/delete it; replay must preserve either outcome. A row from
			// before login_session_id learns its login here, on display token renewal.
			err = tx.QueryRow(ctx, `UPDATE push_devices SET login_session_id=COALESCE(login_session_id,NULLIF($6,'')) WHERE id=$1 AND user_id=$2 AND profile_id=$3 AND device_id=$4 AND platform=$5 RETURNING enabled`, result.RegistrationID, cmd.UserID, cmd.ProfileID, cmd.DeviceID, PushPlatformApple, cmd.LoginSessionID).Scan(&result.Enabled)
			if errors.Is(err, pgx.ErrNoRows) {
				result.Removed = true
			} else if err != nil {
				return ApplePushReceipt{}, err
			}
			if finalize != nil {
				if err = finalize(result); err != nil {
					return ApplePushReceipt{}, err
				}
			}
			return result, tx.Commit(ctx)
		}
	} else if storedUser != 0 && storedUser != cmd.UserID {
		// A reset keeps the owning account until that account registers again.
		return ApplePushReceipt{}, ErrPushInstallationProof
	} else if err = checkPushInstallationOwner(ctx, tx, cmd.DeviceID, PushPlatformApple, cmd.UserID); err != nil {
		return ApplePushReceipt{}, err
	}
	// Fresh row identity also retires pending attempts through their existing FK.
	// An external request already dispatched cannot be recalled by this transaction.
	if _, err = tx.Exec(ctx, `DELETE FROM push_devices WHERE device_id=$1 AND platform=$2`, cmd.DeviceID, PushPlatformApple); err != nil {
		return result, err
	}
	device, err := r.insertApple(ctx, tx, registration, cipher)
	if err != nil {
		return result, err
	}
	result = ApplePushReceipt{Generation: cmd.Generation, RegistrationID: device.ID, ServerDeviceID: device.ServerDeviceID, PushMode: device.PushMode, Enabled: device.Enabled}
	_, err = tx.Exec(ctx, `UPDATE apple_push_installations SET installation_key_hash=$2,generation=$3,user_id=$4,profile_id=$5,intent_hash=$6,registration_id=$7,server_device_id=$8,push_mode=$9 WHERE device_id=$1`, cmd.DeviceID, keyHash, cmd.Generation, cmd.UserID, cmd.ProfileID, intent, result.RegistrationID, result.ServerDeviceID, result.PushMode)
	if err != nil {
		return result, err
	}
	if finalize != nil {
		if err = finalize(result); err != nil {
			return ApplePushReceipt{}, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return result, err
	}
	return result, nil
}

type applePushFinalizingStore interface {
	ApplyApplePushAndFinalize(context.Context, ApplePushCommand, *secret.Cipher, func(ApplePushReceipt) error) (ApplePushReceipt, error)
}

func (s *PushDeviceService) OrderedAppleAvailable() bool {
	if !s.Available() {
		return false
	}
	_, ok := s.store.(applePushFinalizingStore)
	return ok
}
func (s *PushDeviceService) ApplyApplePushAndFinalize(ctx context.Context, cmd ApplePushCommand, finalize func(ApplePushReceipt) error) (ApplePushReceipt, error) {
	if !s.OrderedAppleAvailable() || finalize == nil {
		return ApplePushReceipt{}, ErrPushDeviceUnavailable
	}
	store, ok := s.store.(applePushFinalizingStore)
	if !ok {
		return ApplePushReceipt{}, ErrPushDeviceUnavailable
	}
	return store.ApplyApplePushAndFinalize(ctx, cmd, s.cipher, finalize)
}

// ApplePushRetirement stops delivery to an installation without a login
// session. The installation key is the only authority: an app that removed
// this server has already discarded its session but still holds the key.
type ApplePushRetirement struct {
	DeviceID        string
	InstallationKey string
	Generation      int64
}

// applePushRetiredIntent marks a retired installation. It cannot equal a
// registration intent, which digests a JSON object, so a registration replayed
// at the retirement's generation conflicts instead of succeeding.
var applePushRetiredIntent = pushDigest([]byte("retired"))

func validateApplePushRetirement(cmd ApplePushRetirement) error {
	if cmd.Generation <= 0 || cmd.DeviceID == "" || cmd.DeviceID != strings.TrimSpace(cmd.DeviceID) || len(cmd.DeviceID) > 128 {
		return ErrPushDeviceInvalid
	}
	if !validInstallationKey(cmd.InstallationKey) {
		return ErrPushInstallationProof
	}
	return nil
}

// RetireApplePush applies a retirement as the installation's newest intent.
// It deletes the installation's Apple rows, whose pending attempts cascade, and
// keeps the key hash and owner so a later registration with a higher generation
// resumes through the ordinary ordered path. An installation the server never
// ordered has no key to check; the call then answers removed and writes nothing.
// An installation its owner reset keeps the key the reset was sent with, and a
// registration sent before this retirement may still arrive, so a retirement
// with that key stores its generation as a fence. A retirement with any other
// key writes nothing, as for an installation the server never ordered.
func (r *PushDeviceRepository) RetireApplePush(ctx context.Context, cmd ApplePushRetirement) (ApplePushReceipt, error) {
	if r == nil || r.pool == nil {
		return ApplePushReceipt{}, ErrPushDeviceUnavailable
	}
	if err := validateApplePushRetirement(cmd); err != nil {
		return ApplePushReceipt{}, err
	}
	retired := ApplePushReceipt{Generation: cmd.Generation, PushMode: PushModeOff, Removed: true}
	keyHash := pushDigest([]byte(cmd.InstallationKey))
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return ApplePushReceipt{}, err
	}
	// Rolling back also drops the placeholder row the lock inserts for an
	// unknown installation.
	defer func() { _ = tx.Rollback(ctx) }()
	generation, err := lockApplePushInstallation(ctx, tx, cmd.DeviceID)
	if err != nil {
		return ApplePushReceipt{}, err
	}
	if generation == 0 {
		var reservedFor int
		var resetKey string
		if err = tx.QueryRow(ctx, `SELECT user_id,installation_key_hash FROM apple_push_installations WHERE device_id=$1`, cmd.DeviceID).Scan(&reservedFor, &resetKey); err != nil {
			return ApplePushReceipt{}, err
		}
		// Only the key the owner's reset was sent with can fence. Any other key
		// gets the same answer as an installation the server never ordered.
		if reservedFor == 0 || !hmac.Equal([]byte(resetKey), []byte(keyHash)) {
			return retired, nil
		}
		// The reset already deleted the ordered rows. Rows a legacy writer added
		// since are left alone: this call has no proof that they belong to it.
		if _, err = tx.Exec(ctx, `UPDATE apple_push_installations SET generation=$2,intent_hash=$3,registration_id='',server_device_id='',push_mode=$4 WHERE device_id=$1`, cmd.DeviceID, cmd.Generation, applePushRetiredIntent, PushModeOff); err != nil {
			return ApplePushReceipt{}, err
		}
		return retired, tx.Commit(ctx)
	}
	var storedKey, storedIntent string
	if err = tx.QueryRow(ctx, `SELECT installation_key_hash,intent_hash FROM apple_push_installations WHERE device_id=$1`, cmd.DeviceID).Scan(&storedKey, &storedIntent); err != nil {
		return ApplePushReceipt{}, err
	}
	if !hmac.Equal([]byte(storedKey), []byte(keyHash)) {
		return ApplePushReceipt{}, ErrPushInstallationProof
	}
	if cmd.Generation < generation || (cmd.Generation == generation && storedIntent != applePushRetiredIntent) {
		return ApplePushReceipt{}, ErrPushGenerationConflict
	}
	if cmd.Generation == generation {
		return retired, nil
	}
	// Deleting the rows retires queued attempts through their FK. A provider
	// request already dispatched cannot be recalled.
	if _, err = tx.Exec(ctx, `DELETE FROM push_devices WHERE device_id=$1 AND platform=$2`, cmd.DeviceID, PushPlatformApple); err != nil {
		return ApplePushReceipt{}, err
	}
	if _, err = tx.Exec(ctx, `UPDATE apple_push_installations SET generation=$2,intent_hash=$3,registration_id='',server_device_id='',push_mode=$4 WHERE device_id=$1`, cmd.DeviceID, cmd.Generation, applePushRetiredIntent, PushModeOff); err != nil {
		return ApplePushReceipt{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return ApplePushReceipt{}, err
	}
	return retired, nil
}

type applePushRetiringStore interface {
	RetireApplePush(context.Context, ApplePushRetirement) (ApplePushReceipt, error)
}

// ApplePushRetirementAvailable reports whether ordered Apple storage can
// accept a session-less retirement.
func (s *PushDeviceService) ApplePushRetirementAvailable() bool {
	if !s.Available() {
		return false
	}
	_, ok := s.store.(applePushRetiringStore)
	return ok
}

func (s *PushDeviceService) RetireApplePush(ctx context.Context, cmd ApplePushRetirement) (ApplePushReceipt, error) {
	if !s.Available() {
		return ApplePushReceipt{}, ErrPushDeviceUnavailable
	}
	store, ok := s.store.(applePushRetiringStore)
	if !ok {
		return ApplePushReceipt{}, ErrPushDeviceUnavailable
	}
	return store.RetireApplePush(ctx, cmd)
}

// ApplePushReset asks to drop an Apple installation's binding so the account
// that owns it can register again from scratch. InstallationKey is the
// caller's current key: an installation already bound to it is left alone, so
// a reset retried after its response was lost cannot undo the registration
// that followed it.
type ApplePushReset struct {
	UserID          int
	DeviceID        string
	InstallationKey string
}

// ResetApplePushInstallation clears an installation the caller's account owns
// so its next registration binds a new key at any generation. It deletes the
// installation's Apple rows, whose pending attempts cascade, under the
// installation lock. The row itself is cleared rather than deleted, so a
// registration waiting on the lock reads a cleared installation instead of a
// vanished one. The row keeps its account, so no other account can bind the
// device_id before the owner registers again. It also keeps the hash of the
// reset's key, which a session-less retirement must match to store a fence.
// It reports false, writing nothing, for an installation with no ordered record or one already bound to
// the caller's key. An installation
// another account owns returns ErrPushInstallationProof.
func (r *PushDeviceRepository) ResetApplePushInstallation(ctx context.Context, cmd ApplePushReset) (bool, error) {
	if r == nil || r.pool == nil {
		return false, ErrPushDeviceUnavailable
	}
	if cmd.UserID <= 0 || cmd.DeviceID == "" || cmd.DeviceID != strings.TrimSpace(cmd.DeviceID) || len(cmd.DeviceID) > 128 {
		return false, ErrPushDeviceInvalid
	}
	if !validInstallationKey(cmd.InstallationKey) {
		return false, ErrPushInstallationProof
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	// Rolling back also drops the placeholder row the lock inserts for an
	// unknown installation.
	defer func() { _ = tx.Rollback(ctx) }()
	generation, err := lockApplePushInstallation(ctx, tx, cmd.DeviceID)
	if err != nil {
		return false, err
	}
	var storedKey string
	var storedUser int
	if err = tx.QueryRow(ctx, `SELECT installation_key_hash,user_id FROM apple_push_installations WHERE device_id=$1`, cmd.DeviceID).Scan(&storedKey, &storedUser); err != nil {
		return false, err
	}
	if generation == 0 && storedUser == 0 {
		return false, nil
	}
	if storedUser != cmd.UserID {
		return false, ErrPushInstallationProof
	}
	if generation == 0 || hmac.Equal([]byte(storedKey), []byte(pushDigest([]byte(cmd.InstallationKey)))) {
		return false, nil
	}
	if _, err = tx.Exec(ctx, `DELETE FROM push_devices WHERE device_id=$1 AND platform=$2`, cmd.DeviceID, PushPlatformApple); err != nil {
		return false, err
	}
	// The reset's key stays as the only proof a session-less retirement can
	// give before the owner registers again; generation 0 still lets the next
	// registration bind with any key.
	if _, err = tx.Exec(ctx, `UPDATE apple_push_installations SET installation_key_hash=$2,generation=0,profile_id='',intent_hash='',registration_id='',server_device_id='',push_mode='' WHERE device_id=$1`, cmd.DeviceID, pushDigest([]byte(cmd.InstallationKey))); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

type applePushResettingStore interface {
	ResetApplePushInstallation(context.Context, ApplePushReset) (bool, error)
}

// ApplePushResetAvailable reports whether ordered Apple storage can reset an
// installation for its owning account.
func (s *PushDeviceService) ApplePushResetAvailable() bool {
	if !s.Available() {
		return false
	}
	_, ok := s.store.(applePushResettingStore)
	return ok
}

func (s *PushDeviceService) ResetApplePushInstallation(ctx context.Context, cmd ApplePushReset) (bool, error) {
	if !s.Available() {
		return false, ErrPushDeviceUnavailable
	}
	store, ok := s.store.(applePushResettingStore)
	if !ok {
		return false, ErrPushDeviceUnavailable
	}
	return store.ResetApplePushInstallation(ctx, cmd)
}
