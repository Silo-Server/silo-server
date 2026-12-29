package catalog

import (
	"strings"
	"testing"
)

func normalizePredicateSQL(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func TestOrphanedProvisionalPredicatePreservesDurableMediaItemReferences(t *testing.T) {
	predicate := normalizePredicateSQL(orphanedProvisionalMediaItemPredicate)
	for _, want := range []string{
		"public.abs_bookmarks ref WHERE ref.library_item_id = mi.content_id",
		"public.abs_playback_sessions ref WHERE ref.content_id = mi.content_id",
		"public.abs_rss_feeds ref WHERE ref.library_item_id = mi.content_id",
		"public.episodes ref WHERE ref.series_id = mi.content_id",
		"public.podcast_feeds ref WHERE ref.media_item_id = mi.content_id",
		"public.seasons ref WHERE ref.series_id = mi.content_id",
		"public.user_audio_preferences ref WHERE ref.series_id = mi.content_id",
		"public.user_home_item_dismissals ref WHERE ref.media_item_id = mi.content_id",
		"public.user_home_item_dismissals ref WHERE ref.series_id = mi.content_id",
		"public.user_personal_collection_items ref WHERE ref.media_item_id = mi.content_id",
		"public.user_series_playback_preferences ref WHERE ref.series_id = mi.content_id",
		"public.user_subtitle_preferences ref WHERE ref.series_id = mi.content_id",
		"public.watch_provider_list_items ref WHERE ref.media_item_id = mi.content_id",
		"public.watch_provider_rating_items ref WHERE ref.media_item_id = mi.content_id",
	} {
		if !strings.Contains(predicate, normalizePredicateSQL(want)) {
			t.Fatalf("cleanup predicate missing durable reference guard %q", want)
		}
	}
}
