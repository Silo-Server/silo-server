package playback

import (
	"strings"

	"github.com/google/uuid"
)

// PartyGuestProfilePrefix marks the profile ID of a Watch Party guest without
// an account. A guest's stream belongs to the host's account under this ID, so
// it spends the host's streams and matches none of the host's profiles. No
// profile's own ID contains a colon.
const PartyGuestProfilePrefix = "guest:"

// PartyGuestProfileID is the profile ID of the guest with this seat ID.
func PartyGuestProfileID(guestID string) string {
	return PartyGuestProfilePrefix + strings.ToLower(guestID)
}

// PartyGuestID returns the seat ID a guest's profile ID names, and whether
// profileID is one.
func PartyGuestID(profileID string) (guestID string, ok bool) {
	rest, found := strings.CutPrefix(profileID, PartyGuestProfilePrefix)
	if !found {
		return "", false
	}
	id, err := uuid.Parse(rest)
	if err != nil || id.String() != rest {
		return "", false
	}
	return rest, true
}
