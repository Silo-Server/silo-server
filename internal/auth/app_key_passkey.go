package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/demomode"
	"github.com/Silo-Server/silo-server/internal/models"
)

const maxPasskeyBindings = 16

var (
	ErrPasskeyBindingConflict = errors.New("this passkey tag is already bound or retired")
	ErrPasskeyBindingLimit    = errors.New("too many active passkeys for this person key")
)

// PutPasskeyApproval binds an independent passkey commitment under the
// authority of a live administrator session, or retires its account-local
// tag. A restore can prove an existing binding, never create one.
func (a *AppKeySignIn) PutPasskeyApproval(ctx context.Context, claims *Claims, change appkeys.PasskeyBinding, acting ActingProfile) error {
	if err := SessionAllows(ctx, a.pool, claims, ActionManageKeys); err != nil {
		return err
	}
	if change.Key != nil && !a.AppKeyEnrollmentEnabled() {
		return ErrAppKeySignInDisabled
	}
	var audit *auditmutation.Entry
	err := a.inTx(ctx, func(tx pgx.Tx) error {
		user, err := lockEnabledUser(ctx, tx, claims.UserID)
		if err != nil {
			return err
		}
		if user.Role != models.RoleAdmin {
			return ErrApproverNotAdmin
		}
		if err := recheckActingProfile(ctx, tx, user.ID, acting); err != nil {
			return err
		}
		// Retiring a passkey takes access away, so it needs no fresh step.
		if change.Key != nil {
			if err := requireFreshSecondFactor(WithRequestClaims(ctx, claims), tx, user.ID); err != nil {
				return err
			}
		}
		if err := lockPasskeyChange(ctx, tx, change.Key == nil); err != nil {
			return err
		}
		var bindings map[string]string
		err = tx.QueryRow(ctx, `SELECT passkey_approvals FROM auth_person_keys k
			WHERE user_id = $1 AND key_id = $2 AND revoked_at IS NULL AND `+identityLive+` FOR UPDATE`,
			user.ID, change.PersonKeyID).Scan(&bindings)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPersonKeyConflict
		}
		if err != nil {
			return fmt.Errorf("reading passkey bindings: %w", err)
		}
		// Lock the caller’s session last. Even a retry needs a live session.
		if _, err := sessionProviderChainOf(ctx, tx, claims.SessionID, user.ID); err != nil {
			return err
		}
		value := ""
		if change.Key != nil {
			value = change.Key.String()
		}
		old, exists := bindings[change.Tag]
		if exists && old == value {
			return nil
		}
		if change.Key != nil {
			if exists {
				return ErrPasskeyBindingConflict
			}
			active := 0
			for _, existing := range bindings {
				if existing != "" {
					active++
				}
			}
			if active >= maxPasskeyBindings {
				return ErrPasskeyBindingLimit
			}
		}
		// A removal can arrive before an interrupted registration. Retire
		// its tag even then, so a delayed registration cannot revive it.
		if _, err := tx.Exec(ctx, `UPDATE auth_person_keys
			SET passkey_approvals = passkey_approvals || jsonb_build_object($3::text, $4::text)
			WHERE user_id = $1 AND key_id = $2`, user.ID, change.PersonKeyID, change.Tag, value); err != nil {
			return fmt.Errorf("updating passkey bindings: %w", err)
		}
		audit, err = auditmutation.RecordMutation(ctx, tx, auditmutation.ActionApprovalBindingChanged, auditmutation.TargetUser,
			strconv.Itoa(user.ID), http.StatusNoContent, auditmutation.Created("approval_enabled", change.Key != nil))
		return err
	})
	if err != nil {
		return err
	}
	auditmutation.CommitMutation(ctx, audit)
	return nil
}

// An administrator can remove a binding even with app key sign-in off.
// Demo mode refuses both operations, including across a settings change.
func lockPasskeyChange(ctx context.Context, tx pgx.Tx, removing bool) error {
	if !removing {
		return lockAppKeySwitch(ctx, tx)
	}
	if err := lockSettingsShared(ctx, tx); err != nil {
		return err
	}
	var demo bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM server_settings WHERE key = $1 AND value = $2)`,
		demomode.SettingKey, demomode.OnValue).Scan(&demo); err != nil {
		return fmt.Errorf("checking demo mode: %w", err)
	}
	if demo {
		return ErrAppKeySignInDisabled
	}
	return nil
}

// passkeyApproves checks authority against the device's actual parent key,
// including its database identity. Callers recheck under the account lock
// before granting access. Unbound signers follow the ordinary approval path.
func passkeyApproves(ctx context.Context, db rowQuerier, payload *appkeys.Payload, userID int, personID *string, device appkeys.PublicKey) (bool, error) {
	if payload.PasskeyApproval == nil || personID == nil {
		return false, nil
	}
	var kid, pinned string
	err := db.QueryRow(ctx, `SELECT key_id, COALESCE(passkey_approvals->>($3::text), '')
		FROM auth_person_keys k WHERE user_id = $1 AND id = $2 AND revoked_at IS NULL AND `+identityLive,
		userID, *personID, payload.PasskeyApproval.Tag).Scan(&kid, &pinned)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking passkey approval: %w", err)
	}
	signer, err := payload.ApprovalSigner(userID, kid, device)
	if err != nil {
		return false, err
	}
	return signer.String() == pinned, nil
}
