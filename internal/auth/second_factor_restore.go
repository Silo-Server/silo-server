package auth

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/secret"
)

// RestoredSecondFactors is the two-step sign-in of an account a backup
// restore creates, as the backup holds it. The account uses it: one that
// does not has none.
type RestoredSecondFactors struct {
	// App is the confirmed authenticator app; nil when the backup lacks it.
	App            *RestoredAuthenticator
	RecoveryCodes  []RestoredRecoveryCode
	CodesCreatedAt *time.Time
}

// RestoredAuthenticator is an authenticator app. Secret is sealed for the
// factor row ID names.
type RestoredAuthenticator struct {
	ID          uuid.UUID
	Secret      string
	LastStep    int64
	CreatedAt   time.Time
	ConfirmedAt time.Time
	LastUsedAt  *time.Time
}

// RestoredRecoveryCode is a stored recovery code, used or not.
type RestoredRecoveryCode struct {
	Hash      []byte
	CreatedAt time.Time
	UsedAt    *time.Time
}

// openSecondFactorSecret opens the authenticator secret sealed for factorID.
// A nil cipher opens none.
func openSecondFactorSecret(cipher *secret.Cipher, factorID uuid.UUID, sealed string) (string, bool) {
	if cipher == nil {
		return "", false
	}
	plain, err := cipher.Decrypt(sealed, totpSecretAAD(factorID))
	return plain, err == nil
}

// SecondFactorSecretReadable reports whether cipher opens the authenticator
// secret stored in the factor row factorID.
func SecondFactorSecretReadable(cipher *secret.Cipher, factorID uuid.UUID, sealed string) bool {
	_, ok := openSecondFactorSecret(cipher, factorID, sealed)
	return ok
}

// RestoreSecondFactorsInTx turns two-step sign-in on for userID, an account
// the caller's transaction created, with the backup's factors. They get rows
// of their own, so the secret is sealed again. When cipher cannot open the
// authenticator, or the backup has none, it stores no factor and returns
// false: the account stays enrolled, so its password opens nothing until its
// two-step sign-in is reset.
func RestoreSecondFactorsInTx(ctx context.Context, tx pgx.Tx, cipher *secret.Cipher, userID int, in RestoredSecondFactors) (usable bool, err error) {
	var plain string
	if in.App != nil {
		plain, usable = openSecondFactorSecret(cipher, in.App.ID, in.App.Secret)
	}
	if !usable {
		in.CodesCreatedAt = nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO auth_second_factor_accounts (user_id, enrolled, recovery_codes_created_at) VALUES ($1, true, $2)`,
		userID, in.CodesCreatedAt); err != nil {
		return false, fmt.Errorf("restoring two-step sign-in: %w", err)
	}
	if !usable {
		return false, nil
	}
	id := uuid.New()
	sealed, err := cipher.Encrypt(plain, totpSecretAAD(id))
	if err != nil {
		return false, fmt.Errorf("sealing the restored authenticator: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO auth_second_factors (id, user_id, kind, totp_secret, totp_last_step, created_at, confirmed_at, last_used_at)
		VALUES ($1, $2, 'totp', $3, $4, $5, $6, $7)`,
		id, userID, sealed, in.App.LastStep, in.App.CreatedAt, in.App.ConfirmedAt, in.App.LastUsedAt); err != nil {
		return false, fmt.Errorf("restoring the authenticator: %w", err)
	}
	for _, code := range in.RecoveryCodes {
		if _, err := tx.Exec(ctx, `INSERT INTO auth_recovery_codes (id, user_id, code_hash, created_at, used_at) VALUES ($1, $2, $3, $4, $5)`,
			uuid.New(), userID, code.Hash, code.CreatedAt, code.UsedAt); err != nil {
			return false, fmt.Errorf("restoring recovery codes: %w", err)
		}
	}
	return true, nil
}
