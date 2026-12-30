package auth

import (
	"errors"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// SignInEvidence is what proved the person when a login session opened
// (auth_sessions.sign_in_evidence). It is finer than opened_via, which
// records a directory (LDAP) password, OIDC and a network identity alike as
// provider sessions.
type SignInEvidence string

const (
	// EvidencePassword is the account's Silo password alone.
	EvidencePassword SignInEvidence = "password"
	// EvidenceDirectoryPassword is a directory (LDAP) password alone.
	EvidenceDirectoryPassword SignInEvidence = "directory_password"
	// EvidencePasswordSecondFactor and EvidenceDirectoryPasswordSecondFactor
	// are those passwords followed by a second step.
	EvidencePasswordSecondFactor          SignInEvidence = "password_second_factor"
	EvidenceDirectoryPasswordSecondFactor SignInEvidence = "directory_password_second_factor"
	// EvidenceProvider is an OAuth/OIDC provider's answer, EvidenceNetwork a
	// network identity provider's (Tailscale).
	EvidenceProvider      SignInEvidence = "provider"
	EvidenceNetwork       SignInEvidence = "network"
	EvidenceAppKey        SignInEvidence = "app_key"
	EvidenceDeviceLogin   SignInEvidence = "device_login"
	EvidenceImpersonation SignInEvidence = "impersonation"
	EvidenceDemo          SignInEvidence = "demo"
	// EvidenceSetup is the first-run setup, which has just made the account.
	EvidenceSetup SignInEvidence = "setup"
)

// evidenceOrigins maps each evidence to the opened_via of the sessions it
// opens. Evidence that is not listed opens none.
var evidenceOrigins = map[SignInEvidence]string{
	EvidencePassword:                      models.SessionOpenedPassword,
	EvidencePasswordSecondFactor:          models.SessionOpenedPassword,
	EvidenceSetup:                         models.SessionOpenedPassword,
	EvidenceDirectoryPassword:             models.SessionOpenedProvider,
	EvidenceDirectoryPasswordSecondFactor: models.SessionOpenedProvider,
	EvidenceProvider:                      models.SessionOpenedProvider,
	EvidenceNetwork:                       models.SessionOpenedProvider,
	EvidenceAppKey:                        models.SessionOpenedAppKey,
	EvidenceDeviceLogin:                   models.SessionOpenedDeviceLogin,
	EvidenceImpersonation:                 models.SessionOpenedImpersonation,
	EvidenceDemo:                          models.SessionOpenedDemo,
}

// SignInProof is the evidence a new session opens on. There is no default:
// every sign-in path states its own (createWithQuerier).
type SignInProof struct {
	Evidence SignInEvidence
	// SecondFactorAt is when the second step was proved. The two
	// second-factor evidences always have it. A provider's or network's may:
	// the person then gave a code on the server's own page as well.
	SecondFactorAt time.Time
}

// proofOf is the proof of a sign-in that had no second step.
func proofOf(evidence SignInEvidence) SignInProof { return SignInProof{Evidence: evidence} }

// errSignInProof refuses a new login session whose proof is missing, unknown
// or does not fit how the session says it was opened: a programming error in
// a sign-in path, never a person's mistake.
var errSignInProof = errors.New("a new login session must state what proved the person")

// check refuses a proof that does not fit a session opened via openedVia.
func (p SignInProof) check(openedVia string) error {
	origin, known := evidenceOrigins[p.Evidence]
	stepped := p.Evidence == EvidencePasswordSecondFactor || p.Evidence == EvidenceDirectoryPasswordSecondFactor
	mayStep := stepped || p.Evidence == EvidenceProvider || p.Evidence == EvidenceNetwork
	if !known || origin != openedVia || (stepped && p.SecondFactorAt.IsZero()) || (!mayStep && !p.SecondFactorAt.IsZero()) {
		return errSignInProof
	}
	return nil
}

// withSecondFactor is the evidence of a password sign-in after its second
// step.
func (e SignInEvidence) withSecondFactor() SignInEvidence {
	switch e {
	case EvidencePassword:
		return EvidencePasswordSecondFactor
	case EvidenceDirectoryPassword:
		return EvidenceDirectoryPasswordSecondFactor
	}
	return ""
}
