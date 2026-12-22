package auth

import "errors"

// ErrSetupCodesNotIssued refuses a setup code on a server that accepts setup
// codes but doesn't make them yet (SetSetupCodeIssuance).
var ErrSetupCodesNotIssued = errors.New("this server doesn't issue setup codes")

// SetSetupCodeIssuance turns issuing setup codes on or off; it is off until
// called. Setup codes ship in two releases (docs/architecture/app-keys.md,
// "Setup codes in two releases"): the first accepts them everywhere (sign-in,
// preview, status, undo, the TV tie and its cascade) but issues none, so
// every server of a rolling upgrade to the second, which issues them,
// already understands them. Call it before serving requests.
func (a *AppKeySignIn) SetSetupCodeIssuance(on bool) { a.issueSetupCodes = on }

// SetupCodesIssued reports whether this server issues setup codes
// (getAppKeyCapability's setup_codes).
func (a *AppKeySignIn) SetupCodesIssued() bool { return a.issueSetupCodes }
