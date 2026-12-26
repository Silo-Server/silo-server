package playback

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestStartRequestOriginIsALabelWithOneRule pins the start field origin. A
// request that does not send it is normalized to the same stored body as
// before the field existed, with no origin member. tv is accepted only with
// client-owned progress, because a channel's position is not a resume point;
// a value the server does not know is refused.
func TestStartRequestOriginIsALabelWithOneRule(t *testing.T) {
	position := 812.4
	normalize := func(mutate func(*StartRequestV3)) (StartRequestV3, error) {
		request := validStartRequestV3()
		request.StartPosition = &position
		mutate(&request)
		_, err := request.NormalizeAndValidate()
		return request, err
	}
	plain, err := normalize(func(*StartRequestV3) {})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := json.Marshal(plain)
	if err != nil || plain.Origin != "" || strings.Contains(string(stored), `"origin"`) {
		t.Errorf("a start that names no origin is stored with one: %s (%v)", stored, err)
	}
	for name, c := range map[string]struct {
		origin      PlayOriginV3
		persistence ProgressPersistenceV3
		valid       bool
	}{
		"library":                    {PlayOriginLibraryV3, "", true},
		"library with client":        {PlayOriginLibraryV3, ProgressPersistenceClientV3, true},
		"tv with client progress":    {PlayOriginTVV3, ProgressPersistenceClientV3, true},
		"tv with server progress":    {PlayOriginTVV3, ProgressPersistenceServerV3, false},
		"tv with no progress member": {PlayOriginTVV3, "", false},
		"an unknown origin":          {"cinema", ProgressPersistenceClientV3, false},
		"tv in another case":         {"TV", ProgressPersistenceClientV3, false},
	} {
		_, err := normalize(func(r *StartRequestV3) { r.Origin, r.ProgressPersistence = c.origin, c.persistence })
		if (err == nil) != c.valid {
			t.Errorf("%s: err = %v, want valid = %v", name, err, c.valid)
		}
	}
}
