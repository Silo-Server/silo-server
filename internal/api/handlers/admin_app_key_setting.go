package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/demomode"
)

// appKeySwitch is the app key switch in effect for settings values: the
// auth.app_key_sign_in setting on and demo mode off (auth.AppKeySwitchOn).
func appKeySwitch(values map[string]string) bool {
	return auth.AppKeySwitchOn(values[config.AuthAppKeySignInSettingKey], values[demomode.SettingKey])
}

// checkAppKeySetting applies a settings write that turns the app key switch
// off (auth.app_key_sign_in going off, or demo mode going on, while the other
// leaves keys on). It refuses while an account would be left with no way in
// (auth.CheckAppKeysOff, which names them). Otherwise every login session a
// key opened ends in the write's own transaction, which holds the settings
// lock, so the write and the sweep commit together or not at all, and a key
// path waiting on the lock reads the switch off when it gets it. before and
// after are the effective values. Turning the switch on needs nothing: keys
// were never revoked. While the Owner holds a live key session, only the
// Owner may turn it off (auth.CheckSwitchOffActor, owner_protected); actorID
// is the account making the write. sweep holds the sessions the sweep ended,
// nil when the write does not turn the switch off; the caller hands it to
// afterSwitchOff once the write commits.
func (h *AdminHandler) checkAppKeySetting(ctx context.Context, tx pgx.Tx, actorID int, before, after map[string]string) (sweep *switchOffSweep, err error) {
	if !appKeySwitch(before) || appKeySwitch(after) {
		return nil, nil
	}
	if tx == nil {
		// The sweep must share the write's transaction; only a settings
		// store without one (a test fake) gets here.
		return nil, ErrAdminSettingsUnavailable
	}
	if err := auth.CheckSwitchOffActor(ctx, tx, actorID); err != nil {
		if errors.Is(err, auth.ErrOwnershipChanging) {
			return nil, (&APIError{Status: http.StatusConflict, Code: codeConflict, Message: "The server's ownership is changing. Save again."}).WithCause(err)
		}
		return nil, ownerError(err)
	}
	if err := auth.CheckAppKeysOff(ctx, tx, signInSettingsOf(after)); err != nil {
		return nil, breakGlassError(err)
	}
	ended, err := auth.EndAppKeySessionsTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	return &switchOffSweep{ended: ended}, nil
}

// switchOffSweep is a switch-off's sweep: the key sessions it ended, on every
// account.
type switchOffSweep struct {
	ended []auth.EndedSession
}

// switchOffWithdrawalBudget bounds a switch-off's whole withdrawal, every
// account its sweep reached together, so a coordination store that hangs
// costs one budget rather than one cleanup timeout per session.
const switchOffWithdrawalBudget = time.Minute

// afterSwitchOff runs once a switch-off has committed, after the write's
// settings events have gone out: it records the write and the sessions its
// sweep ended, and withdraws those sessions' direct-connection entries
// (DirectRevoker), as the other paths that end a session do after they
// commit, so a ticket they enrolled stops working at once rather than at its
// lease end. The sweep spans every account, so the withdrawal runs off the
// request, one coordination read per account and under one budget, as other
// post-commit follow-ups do (runPostSplitFollowUps): the write has already
// committed, and nothing the withdrawal meets can fail it or should hold its
// response. The API server that committed the write runs the withdrawal; if
// that server stops first, or the budget runs out, the entries left lapse at
// their lease end, as after any failed withdrawal. sweep is
// checkAppKeySetting's answer; nil, for a write that did not turn the switch
// off, does nothing.
func (h *AdminHandler) afterSwitchOff(ctx context.Context, sweep *switchOffSweep) {
	if sweep == nil {
		return
	}
	slog.InfoContext(ctx, "app key switch turned off; ended key sessions", "component", "auth", "sessions", len(sweep.ended))
	if h.DirectRevoker == nil || len(sweep.ended) == 0 {
		return
	}
	revoker, ended := h.DirectRevoker, sweep.ended
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), switchOffWithdrawalBudget)
		defer cancel()
		// It runs after the response, so nothing above it recovers a panic:
		// the entries it did not reach lapse at their lease end, and the
		// process goes on.
		defer func() {
			if r := recover(); r != nil {
				slog.ErrorContext(ctx, "app key switch-off withdrawal panicked", "component", "auth", "panic", r, "stack", string(debug.Stack()))
			}
		}()
		auth.WithdrawSessions(ctx, revoker, ended)
	}()
}

// AccountsAtRisk lists the accounts change would leave with no way in, for
// the owner's settings page (auth.AccountsAtRisk).
func (h *AdminHandler) AccountsAtRisk(ctx context.Context, change auth.SignInChange) ([]auth.AccountAtRisk, error) {
	if h.pool == nil {
		return nil, ErrAdminSettingsUnavailable
	}
	return auth.AccountsAtRisk(ctx, h.pool, change)
}

// signInSettingsOf is the settings the "no way in" checks read, from
// effective setting values.
func signInSettingsOf(values map[string]string) auth.SignInSettings {
	return auth.SignInSettingsOf(values[config.AuthLocalPasswordLoginSettingKey], values[config.ServerPublicURLSettingKey])
}

// checkPublicURLSetting refuses a settings write that changes
// server.public_url while an account would lose the only provider it can
// sign in with (an OAuth provider needs the address) and have no password
// that signs in (auth.CheckPublicURLChange, which names them).
func (h *AdminHandler) checkPublicURLSetting(ctx context.Context, tx pgx.Tx, before, after map[string]string) error {
	if before[config.ServerPublicURLSettingKey] == after[config.ServerPublicURLSettingKey] {
		return nil
	}
	if tx == nil {
		return ErrAdminSettingsUnavailable
	}
	return breakGlassError(auth.CheckPublicURLChange(ctx, tx, signInSettingsOf(before), signInSettingsOf(after)))
}

// touchesAppKeySwitch reports whether a write of keys could turn the app key
// switch off: it names auth.app_key_sign_in or demo.enabled.
func touchesAppKeySwitch(keys ...string) bool {
	for _, key := range keys {
		if key == config.AuthAppKeySignInSettingKey || key == demomode.SettingKey {
			return true
		}
	}
	return false
}

// inSwitchWriteTx runs write in a transaction that takes, when locking is
// set, the ownership lock (shared) and then every plugin installation row
// (share) before anything else (auth.LockSwitchWrite), so the settings lock
// the write takes next, the Owner check under it (auth.CheckSwitchOffActor)
// and the sweep come after them. The orders are ownership then settings
// (this write), ownership then account rows (an ownership transfer), account
// row then settings (key and password sign-in), and installation row then
// settings (this write, a plugin write, a provider-bound key's sign-in):
// nothing holds the settings lock while it waits for the ownership lock or
// an installation row. Otherwise, or with no database, write runs with no
// transaction of its own (nil), as before.
func (h *AdminHandler) inSwitchWriteTx(ctx context.Context, locking bool, write func(tx pgx.Tx) error) error {
	if !locking || h.pool == nil {
		return write(nil)
	}
	return pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
		if err := auth.LockSwitchWrite(ctx, tx); err != nil {
			return err
		}
		return write(tx)
	})
}
