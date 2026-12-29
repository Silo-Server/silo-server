-- +goose NO TRANSACTION
-- +goose Up
-- The card badge query (catalog.listOverlaySummaries) reads each card's best
-- file with a top-1 lookup per card. This index holds a card's present files
-- in that lookup's order: resolution rank, range rank, then episode and file
-- ID. The lookup then reads one entry per card instead of ranking and sorting
-- every file of a series. The library comes last, after the unique file ID,
-- so it does not change the order, but a profile's library limit becomes an
-- index condition: the scan still steps over the entries of files in
-- libraries the profile can't see, but rejects them there without fetching
-- their table rows. The two rank expressions are
-- catalog.overlaySummaryResolutionRankSQL and overlaySummaryRangeRankSQL
-- without their table alias. The planner uses the index only while they match
-- the query's, so a change to either needs a new migration that rebuilds this
-- index.
--
-- CONCURRENTLY avoids blocking media file writes during the build; it cannot
-- run inside a transaction, hence the NO TRANSACTION annotation above. The
-- index is dropped first so a retry after a failed build, which leaves an
-- invalid index behind, recovers.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_overlay_winner;
CREATE INDEX CONCURRENTLY idx_media_files_overlay_winner
ON public.media_files (
    content_id,
    (CASE resolution
				WHEN '1080p' THEN 1080 WHEN '720p' THEN 720 WHEN '2160p' THEN 2160 WHEN '480p' THEN 480
				ELSE CASE lower(btrim(coalesce(resolution, ''), E' \t\n\013\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000'))
				WHEN '480p' THEN 480 WHEN '720p' THEN 720 WHEN '1080p' THEN 1080
				WHEN '2160p' THEN 2160 WHEN '4320p' THEN 4320 WHEN '4k' THEN 2160 WHEN 'uhd' THEN 2160
				ELSE CASE WHEN lower(btrim(coalesce(resolution, ''), E' \t\n\013\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000')) ~ '^[+-]?0*[0-9]{1,19}p$'
					THEN CASE WHEN substring(lower(btrim(coalesce(resolution, ''), E' \t\n\013\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000')) from '^([+-]?0*[0-9]{1,19})p$')::numeric BETWEEN -9223372036854775808 AND 9223372036854775807
						THEN substring(lower(btrim(coalesce(resolution, ''), E' \t\n\013\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000')) from '^([+-]?0*[0-9]{1,19})p$')::numeric ELSE 0 END
					ELSE 0 END
				END
			END) DESC,
    (CASE WHEN jsonb_path_exists(coalesce(video_tracks, '[]'::jsonb),
					'$[*] ? (@.video_range_type != "SDR" || @.hdr10_plus == true || exists(@.dolby_vision) || @.dv_profile > 0 || (@.color_transfer != "bt709" && @.color_transfer != "smpte170m" && @.color_transfer != "bt470bg" && @.color_transfer != "unknown" && @.color_transfer != ""))') THEN CASE
				WHEN jsonb_path_exists(coalesce(video_tracks, '[]'::jsonb),
					'$[*] ? ((@.dolby_vision.type() == "string" && @.dolby_vision != "") || @.dv_profile > 0 || @.video_range_type like_regex "^DOVI")') THEN 3
				WHEN jsonb_path_exists(coalesce(video_tracks, '[]'::jsonb),
					'$[*] ? (@.hdr10_plus == true || @.video_range_type like_regex "HDR10Plus" || @.video_range_type like_regex "^[\u0009-\u000d \u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]*HDR10[\u0009-\u000d \u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]*$" || @.video_range_type like_regex "WithHDR10[\u0009-\u000d \u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]*$" || @.video_range_type like_regex "^[\u0009-\u000d \u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]*HLG[\u0009-\u000d \u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]*$" || @.video_range_type like_regex "WithHLG[\u0009-\u000d \u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]*$" || @.color_transfer like_regex "smpte2084" flag "i" || @.color_transfer like_regex "arib-std-b67" flag "i")') THEN 2
				WHEN coalesce(hdr, false) THEN 1
				ELSE 0
			END
			WHEN coalesce(hdr, false) THEN 1
			ELSE 0
		END) DESC,
    episode_id,
    id,
    media_folder_id
)
WHERE missing_since IS NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_overlay_winner;
