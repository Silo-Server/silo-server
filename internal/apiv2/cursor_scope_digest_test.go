package apiv2

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
)

// A cursor minted under one set of maturity limits must not resume under
// another: each limit changes which rows the page walks over. Profiles bump
// PolicyRevision when a limit changes, but a policy override can change the
// effective limit without one, so the digest carries the limits themselves.
func TestViewerScopeDigestCoversMaturityLimits(t *testing.T) {
	digest := func(limits access.MaturityLimits) string {
		return viewerScopeDigest(access.SetScope(context.Background(), access.Scope{MaturityLimits: limits}))
	}
	base := digest(access.MaturityLimits{})
	for name, limits := range map[string]access.MaturityLimits{
		"content rating": {MaxContentRating: "PG"},
		"unrated":        {AllowUnratedContent: true},
		"advisory age":   {MaxAdvisoryAge: 10},
		"excluded tag":   {ExcludedTags: []string{"gore"}},
	} {
		if digest(limits) == base {
			t.Errorf("setting the %s limit does not change the cursor scope digest", name)
		}
	}
	if digest(access.MaturityLimits{MaxAdvisoryAge: 10}) == digest(access.MaturityLimits{MaxAdvisoryAge: 13}) {
		t.Error("advisory limits 10 and 13 must digest differently")
	}
	// Requiring an advisory age walks a different, smaller set of rows.
	if digest(access.MaturityLimits{MaxAdvisoryAge: 10}) == digest(access.MaturityLimits{MaxAdvisoryAge: 10, RequireAdvisoryAge: true}) {
		t.Error("requiring an advisory age must change the cursor scope digest")
	}
	// Without a limit the flag renders no SQL, so it must not strand cursors.
	if digest(access.MaturityLimits{RequireAdvisoryAge: true}) != base {
		t.Error("a require flag with no limit changed the cursor scope digest")
	}
	// Tags are free text, so a separator inside one must not collide with two.
	if digest(access.MaturityLimits{ExcludedTags: []string{"a,b"}}) == digest(access.MaturityLimits{ExcludedTags: []string{"a", "b"}}) {
		t.Error("excluding \"a,b\" and excluding \"a\" and \"b\" must digest differently")
	}
}

// The playback-quality ceiling hides movies with no version within it, so a
// cursor minted under one ceiling must not resume under another.
func TestViewerScopeDigestCoversPlaybackQualityCeiling(t *testing.T) {
	digest := func(quality string) string {
		return viewerScopeDigest(access.SetScope(context.Background(), access.Scope{MaxPlaybackQuality: quality}))
	}
	if digest("1080p") == digest("") || digest("1080p") == digest("4k") {
		t.Error("playback-quality ceilings share a cursor scope digest")
	}
	if digest(" 1080P ") != digest("1080p") {
		t.Error("spellings of one ceiling digest differently")
	}
}
