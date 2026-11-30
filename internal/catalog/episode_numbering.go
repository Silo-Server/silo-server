package catalog

// EpisodeNumberingSQL is the provider whose season order the episodes row e
// follows, for a file in the media folder folder: the first metadata provider in the
// folder's episode chain whose episode ID e carries, or empty. Episode rows merge
// metadata providers' episodes by number, in the order of that chain, so it is
// the provider whose numbering the row follows. The legacy flat chain applies
// when the folder has no per-level chain, as metadata.ChainRepository.GetChain
// does. Markers (ExternalIDs.EpisodeNumbering, currentAmendHashSQL) and media
// issues read the same numbering through it.
func EpisodeNumberingSQL(folder string) string {
	return `COALESCE((
	    SELECT c.capability_id
	    FROM library_provider_chains c
	    JOIN plugin_installations pi ON pi.id = c.plugin_installation_id
	    WHERE c.media_folder_id = ` + folder + `
	      AND c.capability_type = 'metadata_provider.v1'
	      AND c.enabled AND pi.enabled
	      AND c.content_level = CASE WHEN EXISTS (
	              SELECT 1 FROM library_provider_chains l
	              WHERE l.media_folder_id = c.media_folder_id AND l.content_level = 'episode'
	          ) THEN 'episode' ELSE '' END
	      AND ((c.capability_id = 'tvdb' AND BTRIM(e.tvdb_id) <> '')
	        OR (c.capability_id = 'tmdb' AND BTRIM(e.tmdb_id) <> ''))
	    ORDER BY c.priority
	    LIMIT 1
	), '')`
}
