package apiv2

import (
	"math"
	"strconv"
	"testing"
)

func TestNumericIdentifiersRequireCanonicalPositiveDecimal(t *testing.T) {
	intParser := func(parse func(ID) (int, *Problem)) func(ID) (int64, *Problem) {
		return func(id ID) (int64, *Problem) {
			n, p := parse(id)
			return int64(n), p
		}
	}
	for name, parse := range map[string]func(ID) (int64, *Problem){
		"API key identifier":  adminAPIKeyID,
		"access_group":        adminGroupID,
		"invitation":          invitationID,
		"invite_code":         intParser(inviteCodeID),
		"plugin_installation": intParser(adminPluginInstallationID),
		"history_import":      intParser(adminHistoryID),
		"library":             intParser(libraryID),
		"scan_library":        intParser(scanControlLibraryID),
		"positive": intParser(func(id ID) (int, *Problem) {
			return id.positive("path.id")
		}),
	} {
		t.Run(name, func(t *testing.T) {
			for _, raw := range []string{"", "007", "+7", "0", "-7", "9223372036854775808", "seven", "7.0", " 7", "7 "} {
				t.Run(raw, func(t *testing.T) {
					if n, p := parse(ID(raw)); p == nil || n != 0 {
						t.Fatalf("accepted noncanonical ID %q: value=%d problem=%v", raw, n, p)
					}
				})
			}
			for _, want := range []int64{1, 7, int64(math.MaxInt)} {
				if n, p := parse(ID(strconv.FormatInt(want, 10))); p != nil || n != want {
					t.Fatalf("canonical ID %d: value=%d problem=%v", want, n, p)
				}
			}
		})
	}
}
