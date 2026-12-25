package apiv2

// leaveWatchPartyGuestOperation ends the caller's own seat, and is the one
// guest operation that a seat which has already ended may still call.
const leaveWatchPartyGuestOperation = "leaveWatchPartyGuestSession"

// Rate-limit buckets of the guest operations.
const (
	bucketWatchPartyGuestClaim = "watch_party_guest_claim"
	bucketWatchPartyGuest      = "watch_party_guest"
)

// WatchPartyGuestService is a guest's way into and out of a party.
type WatchPartyGuestService interface{}

func registerWatchPartyGuest(reg *Registry) {}
