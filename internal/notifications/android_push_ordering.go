package notifications

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/jackc/pgx/v5"
)

var (
	ErrPushGenerationConflict = errors.New("push registration generation conflicts with current installation")
	ErrPushInstallationProof  = errors.New("push installation proof is invalid")
	ErrPushLegacyWriter       = errors.New("this installation requires ordered push registration")
)

type AndroidPushCommand struct {
	UserID          int
	ProfileID       string
	DeviceID        string
	InstallationKey string
	Generation      int64
	Token           string
	PushMode        string
	Remove          bool
	// LoginSessionID is as in ApplePushRegistrationInput.
	LoginSessionID string
}
type AndroidPushReceipt struct {
	Generation     int64
	RegistrationID string
	ServerDeviceID string
	PushMode       string
	Removed        bool
}
type orderedAndroidPushStore interface {
	ApplyAndroidPush(context.Context, AndroidPushCommand, *secret.Cipher) (AndroidPushReceipt, error)
}

func (s *PushDeviceService) ApplyAndroidPush(ctx context.Context, cmd AndroidPushCommand) (AndroidPushReceipt, error) {
	if !s.Available() {
		return AndroidPushReceipt{}, ErrPushDeviceUnavailable
	}
	store, ok := s.store.(orderedAndroidPushStore)
	if !ok {
		return AndroidPushReceipt{}, ErrPushDeviceUnavailable
	}
	return store.ApplyAndroidPush(ctx, cmd, s.cipher)
}

func validateAndroidPushCommand(cmd AndroidPushCommand) (AndroidPushCommand, error) {
	if cmd.UserID <= 0 || strings.TrimSpace(cmd.ProfileID) == "" || cmd.DeviceID == "" || len(cmd.DeviceID) > 128 || cmd.DeviceID != strings.TrimSpace(cmd.DeviceID) || cmd.Generation <= 0 {
		return cmd, ErrPushDeviceInvalid
	}
	if !validInstallationKey(cmd.InstallationKey) {
		return cmd, ErrPushInstallationProof
	}
	if cmd.Remove {
		if cmd.Token != "" || cmd.PushMode != "" {
			return cmd, ErrPushDeviceInvalid
		}
	} else {
		reg, err := normalizeFCMPushRegistration(FCMPushRegistrationInput{DeviceID: cmd.DeviceID, FCMToken: cmd.Token, PushMode: cmd.PushMode})
		if err != nil {
			return cmd, err
		}
		cmd.Token, cmd.PushMode = reg.FCMToken, reg.PushMode
	}
	return cmd, nil
}
func pushDigest(value []byte) string { sum := sha256.Sum256(value); return hex.EncodeToString(sum[:]) }

// androidPushIntent digests what an ordered command asks for, so only an exact
// replay of the newest command matches the stored intent.
func androidPushIntent(cmd AndroidPushCommand) string {
	payload, _ := json.Marshal(struct {
		User                     int
		Profile, TokenHash, Mode string
		Remove                   bool
	}{cmd.UserID, cmd.ProfileID, fcmTokenHash(cmd.Token), cmd.PushMode, cmd.Remove})
	return pushDigest(payload)
}

// lockAndroidPushInstallation serializes bridge and ordered writers across all
// accounts/profiles using this installation. Generation zero is bridge-only.
func lockAndroidPushInstallation(ctx context.Context, tx pgx.Tx, device string) (int64, error) {
	if _, err := tx.Exec(ctx, `INSERT INTO android_push_installations(device_id) VALUES($1) ON CONFLICT DO NOTHING`, device); err != nil {
		return 0, err
	}
	var generation int64
	err := tx.QueryRow(ctx, `SELECT generation FROM android_push_installations WHERE device_id=$1 FOR UPDATE`, device).Scan(&generation)
	return generation, err
}

// ApplyAndroidPush commits the installation command and device change together.
// Only the latest exact intent can replay; a tombstone never recreates a device.
func (r *PushDeviceRepository) ApplyAndroidPush(ctx context.Context, cmd AndroidPushCommand, cipher *secret.Cipher) (AndroidPushReceipt, error) {
	var result AndroidPushReceipt
	if r == nil || r.pool == nil || cipher == nil {
		return result, ErrPushDeviceUnavailable
	}
	cmd, err := validateAndroidPushCommand(cmd)
	if err != nil {
		return result, err
	}
	intent := androidPushIntent(cmd)
	keyHash := pushDigest([]byte(cmd.InstallationKey))
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	generation, err := lockAndroidPushInstallation(ctx, tx, cmd.DeviceID)
	if err != nil {
		return result, err
	}
	var storedKey, storedIntent, profile string
	var user int
	err = tx.QueryRow(ctx, `SELECT installation_key_hash,intent_hash,user_id,profile_id,generation,registration_id,server_device_id,push_mode,removed FROM android_push_installations WHERE device_id=$1`, cmd.DeviceID).Scan(&storedKey, &storedIntent, &user, &profile, &result.Generation, &result.RegistrationID, &result.ServerDeviceID, &result.PushMode, &result.Removed)
	if err != nil {
		return result, err
	}
	if generation > 0 {
		if !hmac.Equal([]byte(storedKey), []byte(keyHash)) {
			if user == cmd.UserID {
				return AndroidPushReceipt{}, ErrPushInstallationKeyMismatch
			}
			return AndroidPushReceipt{}, ErrPushInstallationProof
		}
		// A retirement that fenced a reset stored no profile, because the reset
		// cleared it, so a removal from any of the owner's profiles matches it.
		fencedReset := cmd.Remove && result.Removed && profile == "" && user == cmd.UserID
		if cmd.Generation < generation || (cmd.Generation == generation && intent != storedIntent && !fencedReset) {
			return AndroidPushReceipt{}, ErrPushGenerationConflict
		}
		if cmd.Generation == generation {
			return result, tx.Commit(ctx)
		}
		if cmd.Remove && !fencedReset && (user != cmd.UserID || profile != cmd.ProfileID) {
			return AndroidPushReceipt{}, ErrPushGenerationConflict
		}
	} else if user != 0 && user != cmd.UserID {
		// A reset keeps the owning account until that account registers again.
		return AndroidPushReceipt{}, ErrPushInstallationProof
	} else {
		// Bootstrap cannot take over an existing legacy registration owned by a
		// different account. Bind while its existing account is still selected.
		if err = checkPushInstallationOwner(ctx, tx, cmd.DeviceID, PushPlatformAndroid, cmd.UserID); err != nil {
			return AndroidPushReceipt{}, err
		}
		if cmd.Remove {
			var foreign bool
			err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM push_devices WHERE device_id=$1 AND platform=$2 AND profile_id<>$3)`, cmd.DeviceID, PushPlatformAndroid, cmd.ProfileID).Scan(&foreign)
			if err != nil {
				return result, err
			}
			if foreign {
				return AndroidPushReceipt{}, ErrPushGenerationConflict
			}
		}
	}
	// New row identity fences outcomes from an already in-flight provider call.
	// Cascading deletion retires old pending/retry attempts; it cannot unsend an
	// external request that already left the server.
	if _, err = tx.Exec(ctx, `DELETE FROM push_devices WHERE device_id=$1 AND platform=$2`, cmd.DeviceID, PushPlatformAndroid); err != nil {
		return result, err
	}
	result = AndroidPushReceipt{Generation: cmd.Generation, Removed: cmd.Remove}
	if !cmd.Remove {
		device, err := r.insertFCM(ctx, tx, FCMPushDeviceRegistration{UserID: cmd.UserID, ProfileID: cmd.ProfileID, DeviceID: cmd.DeviceID, FCMToken: cmd.Token, PushMode: cmd.PushMode, LoginSessionID: cmd.LoginSessionID}, cipher)
		if err != nil {
			return result, err
		}
		result.RegistrationID, result.ServerDeviceID, result.PushMode = device.ID, device.ServerDeviceID, device.PushMode
	}
	_, err = tx.Exec(ctx, `UPDATE android_push_installations SET installation_key_hash=$2,generation=$3,user_id=$4,profile_id=$5,intent_hash=$6,registration_id=$7,server_device_id=$8,push_mode=$9,removed=$10 WHERE device_id=$1`, cmd.DeviceID, keyHash, cmd.Generation, cmd.UserID, cmd.ProfileID, intent, result.RegistrationID, result.ServerDeviceID, result.PushMode, result.Removed)
	if err != nil {
		return result, err
	}
	if err = tx.Commit(ctx); err != nil {
		return result, fmt.Errorf("commit ordered push registration: %w", err)
	}
	return result, nil
}

func (s *PushDeviceService) OrderedAndroidAvailable() bool {
	if !s.Available() {
		return false
	}
	_, ok := s.store.(orderedAndroidPushStore)
	return ok
}

// AndroidPushRetirement stops delivery to an installation without a login
// session. The installation key is the only authority: an app that removed
// this server or signed out has already cleared its login but still holds the key.
type AndroidPushRetirement struct {
	DeviceID        string
	InstallationKey string
	Generation      int64
}

func validateAndroidPushRetirement(cmd AndroidPushRetirement) error {
	if cmd.Generation <= 0 || cmd.DeviceID == "" || len(cmd.DeviceID) > 128 || cmd.DeviceID != strings.TrimSpace(cmd.DeviceID) {
		return ErrPushDeviceInvalid
	}
	if !validInstallationKey(cmd.InstallationKey) {
		return ErrPushInstallationProof
	}
	return nil
}

// RetireAndroidPush applies an ordered removal at the command's generation on
// behalf of the installation's stored owner, authorized by the key hash instead
// of a login. It deletes the installation's Android rows, whose pending attempts
// cascade, and records the owner's removal intent, so the owner's own removal at
// that generation replays and a registration there conflicts. A later
// registration with a higher generation and the same key resumes through
// ApplyAndroidPush. An installation with no ordered record has no key to check;
// the call then answers removed and writes nothing. An installation its owner
// reset keeps the key the reset was sent with, and a registration sent before
// this retirement may still arrive, so a retirement with that key stores its
// generation as a fence. A retirement with any other key writes nothing, as for
// an installation the server never ordered.
func (r *PushDeviceRepository) RetireAndroidPush(ctx context.Context, cmd AndroidPushRetirement) (AndroidPushReceipt, error) {
	if r == nil || r.pool == nil {
		return AndroidPushReceipt{}, ErrPushDeviceUnavailable
	}
	if err := validateAndroidPushRetirement(cmd); err != nil {
		return AndroidPushReceipt{}, err
	}
	retired := AndroidPushReceipt{Generation: cmd.Generation, Removed: true}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return AndroidPushReceipt{}, err
	}
	// Rolling back also drops the placeholder row the lock inserts for an
	// unknown installation.
	defer func() { _ = tx.Rollback(ctx) }()
	generation, err := lockAndroidPushInstallation(ctx, tx, cmd.DeviceID)
	if err != nil {
		return AndroidPushReceipt{}, err
	}
	keyHash := pushDigest([]byte(cmd.InstallationKey))
	if generation == 0 {
		var reservedFor int
		var resetKey string
		if err = tx.QueryRow(ctx, `SELECT user_id,installation_key_hash FROM android_push_installations WHERE device_id=$1`, cmd.DeviceID).Scan(&reservedFor, &resetKey); err != nil {
			return AndroidPushReceipt{}, err
		}
		// Only the key the owner's reset was sent with can fence. Any other key
		// gets the same answer as an installation the server never ordered.
		if reservedFor == 0 || !hmac.Equal([]byte(resetKey), []byte(keyHash)) {
			return retired, nil
		}
		// The reset already deleted the ordered rows. Rows a legacy writer added
		// since are left alone: this call has no proof that they belong to it.
		intent := androidPushIntent(AndroidPushCommand{UserID: reservedFor, Remove: true})
		if _, err = tx.Exec(ctx, `UPDATE android_push_installations SET generation=$2,intent_hash=$3,registration_id='',server_device_id='',push_mode='',removed=true WHERE device_id=$1`, cmd.DeviceID, cmd.Generation, intent); err != nil {
			return AndroidPushReceipt{}, err
		}
		return retired, tx.Commit(ctx)
	}
	var storedKey, profile string
	var user int
	var removed bool
	if err = tx.QueryRow(ctx, `SELECT installation_key_hash,user_id,profile_id,removed FROM android_push_installations WHERE device_id=$1`, cmd.DeviceID).Scan(&storedKey, &user, &profile, &removed); err != nil {
		return AndroidPushReceipt{}, err
	}
	if !hmac.Equal([]byte(storedKey), []byte(keyHash)) {
		return AndroidPushReceipt{}, ErrPushInstallationProof
	}
	if cmd.Generation < generation || (cmd.Generation == generation && !removed) {
		return AndroidPushReceipt{}, ErrPushGenerationConflict
	}
	if cmd.Generation == generation {
		return retired, nil
	}
	// Deleting the rows retires queued attempts through their FK. A provider
	// request already dispatched cannot be recalled.
	if _, err = tx.Exec(ctx, `DELETE FROM push_devices WHERE device_id=$1 AND platform=$2`, cmd.DeviceID, PushPlatformAndroid); err != nil {
		return AndroidPushReceipt{}, err
	}
	intent := androidPushIntent(AndroidPushCommand{UserID: user, ProfileID: profile, Remove: true})
	if _, err = tx.Exec(ctx, `UPDATE android_push_installations SET generation=$2,intent_hash=$3,registration_id='',server_device_id='',push_mode='',removed=true WHERE device_id=$1`, cmd.DeviceID, cmd.Generation, intent); err != nil {
		return AndroidPushReceipt{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return AndroidPushReceipt{}, fmt.Errorf("commit Android push retirement: %w", err)
	}
	return retired, nil
}

type androidPushRetiringStore interface {
	RetireAndroidPush(context.Context, AndroidPushRetirement) (AndroidPushReceipt, error)
}

// AndroidPushRetirementAvailable reports whether ordered Android storage can
// accept a session-less retirement.
func (s *PushDeviceService) AndroidPushRetirementAvailable() bool {
	if !s.Available() {
		return false
	}
	_, ok := s.store.(androidPushRetiringStore)
	return ok
}

func (s *PushDeviceService) RetireAndroidPush(ctx context.Context, cmd AndroidPushRetirement) (AndroidPushReceipt, error) {
	if !s.Available() {
		return AndroidPushReceipt{}, ErrPushDeviceUnavailable
	}
	store, ok := s.store.(androidPushRetiringStore)
	if !ok {
		return AndroidPushReceipt{}, ErrPushDeviceUnavailable
	}
	return store.RetireAndroidPush(ctx, cmd)
}

// AndroidPushReset asks to drop an Android installation's binding so the
// account that owns it can register again from scratch. InstallationKey is the
// caller's current key: an installation already bound to it is left alone, so
// a reset retried after its response was lost cannot undo the registration
// that followed it.
type AndroidPushReset struct {
	UserID          int
	DeviceID        string
	InstallationKey string
}

// ResetAndroidPushInstallation clears an installation the caller's account
// owns so its next registration binds a new key at any generation, as after a
// reinstall or a cleared app storage. It deletes the installation's Android
// rows, whose pending attempts cascade, under the installation lock. The row
// itself is cleared rather than deleted, so a registration waiting on the lock
// reads a cleared installation instead of a vanished one. The row keeps its
// account, so no other account can bind the device_id before the owner
// registers again. It also keeps the hash of the reset's key, which a
// session-less retirement must match to store a fence, so a later reset with
// another key replaces that hash even before the owner registers. It reports
// false, writing nothing, for an installation with no ordered record or one
// already bound to, or reset with, the caller's key. An installation another
// account owns returns ErrPushInstallationProof.
func (r *PushDeviceRepository) ResetAndroidPushInstallation(ctx context.Context, cmd AndroidPushReset) (bool, error) {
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
	generation, err := lockAndroidPushInstallation(ctx, tx, cmd.DeviceID)
	if err != nil {
		return false, err
	}
	var storedKey string
	var storedUser int
	if err = tx.QueryRow(ctx, `SELECT installation_key_hash,user_id FROM android_push_installations WHERE device_id=$1`, cmd.DeviceID).Scan(&storedKey, &storedUser); err != nil {
		return false, err
	}
	if generation == 0 && storedUser == 0 {
		return false, nil
	}
	if storedUser != cmd.UserID {
		return false, ErrPushInstallationProof
	}
	if hmac.Equal([]byte(storedKey), []byte(pushDigest([]byte(cmd.InstallationKey)))) {
		return false, nil
	}
	if _, err = tx.Exec(ctx, `DELETE FROM push_devices WHERE device_id=$1 AND platform=$2`, cmd.DeviceID, PushPlatformAndroid); err != nil {
		return false, err
	}
	// The reset's key stays as the only proof a session-less retirement can
	// give before the owner registers again; generation 0 still lets the next
	// registration bind with any key.
	if _, err = tx.Exec(ctx, `UPDATE android_push_installations SET installation_key_hash=$2,generation=0,profile_id='',intent_hash='',registration_id='',server_device_id='',push_mode='',removed=false WHERE device_id=$1`, cmd.DeviceID, pushDigest([]byte(cmd.InstallationKey))); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

type androidPushResettingStore interface {
	ResetAndroidPushInstallation(context.Context, AndroidPushReset) (bool, error)
}

// AndroidPushResetAvailable reports whether ordered Android storage can reset
// an installation for its owning account.
func (s *PushDeviceService) AndroidPushResetAvailable() bool {
	if !s.Available() {
		return false
	}
	_, ok := s.store.(androidPushResettingStore)
	return ok
}

func (s *PushDeviceService) ResetAndroidPushInstallation(ctx context.Context, cmd AndroidPushReset) (bool, error) {
	if !s.Available() {
		return false, ErrPushDeviceUnavailable
	}
	store, ok := s.store.(androidPushResettingStore)
	if !ok {
		return false, ErrPushDeviceUnavailable
	}
	return store.ResetAndroidPushInstallation(ctx, cmd)
}
