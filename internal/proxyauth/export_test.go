package proxyauth

import "time"

// SetRelayProofClockForTest replaces the clock proofs judge expiry by.
func SetRelayProofClockForTest(proofs *RelayProofs, now func() time.Time) {
	proofs.now = now
}
