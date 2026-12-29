package metadata

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"sort"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/naming"
	"github.com/Silo-Server/silo-server/internal/notifications"
)

// existingEpisode is a stored episode row as the renumber planner sees it.
type existingEpisode struct {
	ContentID string
	Season    int
	Episode   int
	// IDs holds the row's provider episode IDs by provider key (tvdb, tmdb,
	// imdb); empty values are absent.
	IDs map[string]string
	// Fallback marks a placeholder the scanner made for a file no order
	// placed.
	Fallback bool
	// File is the row's own file numbers; nil when its file numbers are its
	// shown ones.
	File *episodeSlot
}

// fileSlot is the numbers the row's file is named with.
func (row existingEpisode) fileSlot() episodeSlot {
	if row.File != nil {
		return *row.File
	}
	return episodeSlot{row.Season, row.Episode}
}

// episodeMove gives a stored row new numbers.
type episodeMove struct {
	ContentID   string
	FromSeason  int
	FromEpisode int
	ToSeason    int
	ToEpisode   int
	// KeepFileNumbers records From as the row's file numbers, which were its
	// shown ones: a parked placeholder still stands in for the file it was
	// made for.
	KeepFileNumbers bool
}

// episodeMerge folds a duplicate row into the row of the same episode: its
// user state and files move to Into and the row goes.
type episodeMerge struct {
	From string
	Into string
}

// episodeRenumberPlan is what planEpisodeRenumber decided.
type episodeRenumberPlan struct {
	Moves  []episodeMove
	Merges []episodeMerge
}

type episodeSlot struct{ season, episode int }

// renumberIDKeys are the provider ID columns an episode row carries, in the
// order the planner trusts them after the structure provider's own key.
var renumberIDKeys = []string{contentid.ProviderTVDB, contentid.ProviderTMDB, contentid.ProviderIMDB}

// planEpisodeRenumber works out which stored rows must take new numbers so
// the series matches targets, the episodes its structure provider returned.
// Each target claims the row carrying the structure provider's ID for it,
// else a row sharing another provider ID, else the row already at its
// numbers when that row is not another episode of the structure provider.
// A claimed row whose numbers differ moves. A row nobody claims that shares a
// provider ID with a target is a duplicate of that target's row (an earlier
// numbering left it) and merges into it. Any other row nobody claims that
// sits on a target's numbers is parked after the last episode of its season:
// it may hold files or watch history, so it is never dropped here.
//
// A scanner placeholder stands in for the episode whose file it holds, so it
// belongs to the target whose file numbers (fileNumbers: the targets carry
// them; else their own numbers) are the placeholder's: that target claims it,
// or, when another row already is that episode, it merges into that row. A
// placeholder no target's file numbers name is parked like any other row,
// and relinking its file later retires it.
//
// Moves come back as the claimed rows' moves, ordered by their current
// numbers, then the parked rows', in the same order.
func planEpisodeRenumber(existing []existingEpisode, targets []EpisodeResult, structureKey string, fileNumbers bool) episodeRenumberPlan {
	keys := renumberKeys(structureKey)
	claims := newRenumberClaims(len(targets))
	claims.claimByIDs(existing, targets, keys)
	placeholderMerges, merged := claims.claimPlaceholdersByFile(existing, targets, fileNumbers)
	claims.claimBySlot(existing, targets, structureKey)
	merges := duplicateMerges(existing, targets, keys, claims, merged)
	merges = append(merges, placeholderMerges...)
	moves, lastEpisode := claimedMoves(existing, targets, claims, merged)
	parked := parkUnclaimed(existing, targets, claims, merged, lastEpisode)
	return episodeRenumberPlan{Moves: append(moves, parked...), Merges: merges}
}

// renumberKeys lists the provider ID keys in the order the planner trusts
// them: the structure provider's own key first.
func renumberKeys(structureKey string) []string {
	keys := make([]string, 0, len(renumberIDKeys))
	keys = append(keys, structureKey)
	for _, key := range renumberIDKeys {
		if key != structureKey {
			keys = append(keys, key)
		}
	}
	return keys
}

// renumberClaims records which stored row each target claimed.
type renumberClaims struct {
	claimedBy map[int]int // existing index -> target index
	claimOf   map[int]int // target index -> existing index
}

func newRenumberClaims(n int) renumberClaims {
	return renumberClaims{claimedBy: make(map[int]int, n), claimOf: make(map[int]int, n)}
}

func (c renumberClaims) claim(target, row int) {
	c.claimedBy[row] = target
	c.claimOf[target] = row
}

// claimByIDs lets each target claim the unclaimed row sharing its ID, key by
// key in keys' order.
func (c renumberClaims) claimByIDs(existing []existingEpisode, targets []EpisodeResult, keys []string) {
	for _, key := range keys {
		byValue := make(map[string]int)
		for i, row := range existing {
			if _, taken := c.claimedBy[i]; taken {
				continue
			}
			if value := row.IDs[key]; value != "" {
				byValue[value] = i
			}
		}
		for t, target := range targets {
			if _, done := c.claimOf[t]; done {
				continue
			}
			value := target.ProviderIDs[key]
			if value == "" {
				continue
			}
			if row, ok := byValue[value]; ok {
				c.claim(t, row)
				delete(byValue, value)
			}
		}
	}
}

// claimPlaceholdersByFile gives each unclaimed scanner placeholder to the
// target whose file numbers are the placeholder's file numbers (the scanner
// made it at its file's numbers, and parking keeps them): an unclaimed target
// claims it; a placeholder whose target already claimed a row merges into that
// row. merged marks the
// placeholders that merge. A target whose file order lacks the episode
// (fileNumbers and not FileNumbered) names no file.
func (c renumberClaims) claimPlaceholdersByFile(existing []existingEpisode, targets []EpisodeResult, fileNumbers bool) (merges []episodeMerge, merged map[int]bool) {
	merged = make(map[int]bool)
	byFile := make(map[episodeSlot]int, len(targets))
	for t, target := range targets {
		slot := episodeSlot{target.SeasonNumber, target.EpisodeNumber}
		if fileNumbers {
			if !target.FileNumbered {
				continue
			}
			slot = episodeSlot{target.FileSeasonNumber, target.FileEpisodeNumber}
		}
		if _, taken := byFile[slot]; !taken {
			byFile[slot] = t
		}
	}
	for i, row := range existing {
		if !row.Fallback {
			continue
		}
		if _, taken := c.claimedBy[i]; taken {
			continue
		}
		t, ok := byFile[row.fileSlot()]
		if !ok {
			continue
		}
		if into, claimed := c.claimOf[t]; claimed {
			merges = append(merges, episodeMerge{From: row.ContentID, Into: existing[into].ContentID})
			merged[i] = true
			continue
		}
		c.claim(t, i)
	}
	return merges, merged
}

// claimBySlot lets each target still unclaimed claim the unclaimed row at its
// numbers, unless that row is another episode of the structure provider or a
// scanner placeholder (claimPlaceholdersByFile placed those by their files).
func (c renumberClaims) claimBySlot(existing []existingEpisode, targets []EpisodeResult, structureKey string) {
	atSlot := make(map[episodeSlot]int, len(existing))
	for i, row := range existing {
		if !row.Fallback {
			atSlot[episodeSlot{row.Season, row.Episode}] = i
		}
	}
	for t, target := range targets {
		if _, done := c.claimOf[t]; done {
			continue
		}
		row, ok := atSlot[episodeSlot{target.SeasonNumber, target.EpisodeNumber}]
		if !ok {
			continue
		}
		if _, taken := c.claimedBy[row]; taken {
			continue
		}
		own := existing[row].IDs[structureKey]
		if own != "" && own != target.ProviderIDs[structureKey] {
			continue
		}
		c.claim(t, row)
	}
}

// duplicateMerges merges each unclaimed row sharing a provider ID with a
// claimed target into that target's row, skipping rows already merged, and
// adds the rows that merge to merged.
func duplicateMerges(existing []existingEpisode, targets []EpisodeResult, keys []string, claims renumberClaims, merged map[int]bool) (merges []episodeMerge) {
	targetByID := make(map[string]int)
	for t, target := range targets {
		for key, value := range target.ProviderIDs {
			if value != "" {
				targetByID[key+"\x00"+value] = t
			}
		}
	}
	for i, row := range existing {
		if _, ok := claims.claimedBy[i]; ok || merged[i] {
			continue
		}
		for _, key := range keys {
			value := row.IDs[key]
			if value == "" {
				continue
			}
			t, ok := targetByID[key+"\x00"+value]
			if !ok {
				continue
			}
			if into, claimed := claims.claimOf[t]; claimed {
				merges = append(merges, episodeMerge{From: row.ContentID, Into: existing[into].ContentID})
				merged[i] = true
				break
			}
		}
	}
	return merges
}

// claimedMoves lists the moves of the claimed rows whose numbers differ from
// their target's, ordered by their current numbers. lastEpisode is the last
// episode number of each season among the targets and the rows that stay off
// the targets' numbers.
func claimedMoves(existing []existingEpisode, targets []EpisodeResult, claims renumberClaims, merged map[int]bool) (moves []episodeMove, lastEpisode map[int]int) {
	targetSlots := targetSlotsOf(targets)
	lastEpisode = make(map[int]int)
	for _, target := range targets {
		lastEpisode[target.SeasonNumber] = max(lastEpisode[target.SeasonNumber], target.EpisodeNumber)
	}
	for i, row := range existing {
		if merged[i] {
			continue
		}
		if t, ok := claims.claimedBy[i]; ok {
			target := targets[t]
			if row.Season != target.SeasonNumber || row.Episode != target.EpisodeNumber {
				moves = append(moves, episodeMove{
					ContentID: row.ContentID, FromSeason: row.Season, FromEpisode: row.Episode,
					ToSeason: target.SeasonNumber, ToEpisode: target.EpisodeNumber,
				})
			}
			continue
		}
		if _, onTarget := targetSlots[episodeSlot{row.Season, row.Episode}]; !onTarget {
			lastEpisode[row.Season] = max(lastEpisode[row.Season], row.Episode)
		}
	}
	sortMoves(moves)
	return moves, lastEpisode
}

// parkUnclaimed moves each row nobody claimed or merged that sits on a
// target's numbers after the last episode of its season, ordered by its
// current numbers. lastEpisode advances as rows park. A placeholder named by
// its shown numbers keeps them as its file numbers, so a later refresh still
// finds it by its file rather than by the numbers it was parked at.
func parkUnclaimed(existing []existingEpisode, targets []EpisodeResult, claims renumberClaims, merged map[int]bool, lastEpisode map[int]int) (parked []episodeMove) {
	targetAt := targetSlotsOf(targets)
	for i, row := range existing {
		if _, ok := claims.claimedBy[i]; ok || merged[i] {
			continue
		}
		if _, onTarget := targetAt[episodeSlot{row.Season, row.Episode}]; !onTarget {
			continue
		}
		lastEpisode[row.Season]++
		parked = append(parked, episodeMove{
			ContentID: row.ContentID, FromSeason: row.Season, FromEpisode: row.Episode,
			ToSeason: row.Season, ToEpisode: lastEpisode[row.Season],
			KeepFileNumbers: row.Fallback && row.File == nil,
		})
	}
	sortMoves(parked)
	return parked
}

// targetSlotsOf maps each target's numbers to its index; a later target at
// the same numbers wins.
func targetSlotsOf(targets []EpisodeResult) map[episodeSlot]int {
	at := make(map[episodeSlot]int, len(targets))
	for t, target := range targets {
		at[episodeSlot{target.SeasonNumber, target.EpisodeNumber}] = t
	}
	return at
}

func sortMoves(moves []episodeMove) {
	sort.SliceStable(moves, func(i, j int) bool {
		if moves[i].FromSeason != moves[j].FromSeason {
			return moves[i].FromSeason < moves[j].FromSeason
		}
		return moves[i].FromEpisode < moves[j].FromEpisode
	})
}

// applyEpisodeRenumber gives the series' rows the numbers moves assign, inside
// tx. A row keeps its content ID: only its numbers move, so watch state,
// Jellyfin item IDs and every other reference keep pointing at the same
// episode. Rows pass through temporary negative numbers first, so episodes can
// trade numbers under the unique (series_id, season_number, episode_number).
// The moved rows' availability records take their new numbers too, and a
// move that keeps its file numbers (KeepFileNumbers) records the row's old
// numbers as them. The caller
// holds the series' episode work and commits.
func applyEpisodeRenumber(ctx context.Context, tx pgx.Tx, seriesID string, moves []episodeMove) error {
	if len(moves) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR UPDATE`, seriesID); err != nil {
		return fmt.Errorf("renumber: lock series %s: %w", seriesID, err)
	}

	// Free every slot first: numbers go negative, which no episode uses.
	for i, move := range moves {
		if _, err := tx.Exec(ctx, `
			UPDATE episodes SET episode_number = $3
			WHERE series_id = $1 AND content_id = $2`,
			seriesID, move.ContentID, -(i + 1)); err != nil {
			return fmt.Errorf("renumber: park %s: %w", move.ContentID, err)
		}
	}
	moved := make([]string, len(moves))
	for i, move := range moves {
		moved[i] = move.ContentID
		if _, err := tx.Exec(ctx, `
			UPDATE episodes e
			SET season_number = $3, episode_number = $4,
			    season_id = COALESCE(
			        (SELECT s.content_id FROM seasons s WHERE s.series_id = $1 AND s.season_number = $3),
			        e.season_id),
			    file_season_number = CASE WHEN $5 AND e.file_season_number IS NULL THEN $6 ELSE e.file_season_number END,
			    file_episode_number = CASE WHEN $5 AND e.file_season_number IS NULL THEN $7 ELSE e.file_episode_number END,
			    updated_at = now()
			WHERE e.series_id = $1 AND e.content_id = $2`,
			seriesID, move.ContentID, move.ToSeason, move.ToEpisode,
			move.KeepFileNumbers, move.FromSeason, move.FromEpisode); err != nil {
			return fmt.Errorf("renumber: move %s to S%dE%d: %w", move.ContentID, move.ToSeason, move.ToEpisode, err)
		}
	}
	if err := notifications.RekeyEpisodeAvailability(ctx, tx, seriesID, moved); err != nil {
		return fmt.Errorf("renumber: %w", err)
	}
	return nil
}

// freeTakenEpisodeIDs gives each episode about to be written a generated
// content ID when another row holds the one it carries. A renumbered episode
// keeps the ID composed from the numbers it was created at, so the ID a new
// episode composes from its numbers can belong to an episode now at other
// numbers; reusing it would address that episode. An episode whose ID its
// own row holds (the row at its numbers) keeps it. One query checks all.
func (s *MetadataService) freeTakenEpisodeIDs(ctx context.Context, episodes []*models.Episode) {
	if s.dbPool == nil || len(episodes) == 0 {
		return
	}
	ids := make([]string, 0, len(episodes))
	for _, ep := range episodes {
		ids = append(ids, ep.ContentID)
	}
	rows, err := s.dbPool.Query(ctx, `
		SELECT content_id, series_id, season_number, episode_number
		FROM episodes WHERE content_id = ANY($1::text[])`, ids)
	if err != nil {
		slog.WarnContext(ctx, "metadata: checking new episode ids failed", "component", "metadata", "error", err)
		return
	}
	type holder struct {
		series          string
		season, episode int
	}
	held := make(map[string]holder)
	for rows.Next() {
		var id string
		var h holder
		if err := rows.Scan(&id, &h.series, &h.season, &h.episode); err != nil {
			rows.Close()
			slog.WarnContext(ctx, "metadata: checking new episode ids failed", "component", "metadata", "error", err)
			return
		}
		held[id] = h
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		slog.WarnContext(ctx, "metadata: checking new episode ids failed", "component", "metadata", "error", err)
		return
	}
	for _, ep := range episodes {
		h, ok := held[ep.ContentID]
		if !ok || (h.series == ep.SeriesID && h.season == ep.SeasonNumber && h.episode == ep.EpisodeNumber) {
			continue
		}
		fresh, err := generateContentID()
		if err != nil {
			slog.WarnContext(ctx, "metadata: generating episode id failed", "component", "metadata", "error", err)
			continue
		}
		slog.InfoContext(ctx, "metadata: new episode takes a generated id; another episode holds its composed id",
			"component", "metadata", "series_id", ep.SeriesID, "season", ep.SeasonNumber, "episode", ep.EpisodeNumber,
			"held_id", ep.ContentID, "id", fresh)
		ep.ContentID = fresh
	}
}

// renumberSeriesEpisodes moves the series' stored episode rows to the
// numbers targets give them (planEpisodeRenumber, applyEpisodeRenumber), in
// one transaction. A scan recording the same episodes' availability can
// deadlock with it, and a failed renumber waits for the next refresh, so it is
// retried.
func (s *MetadataService) renumberSeriesEpisodes(ctx context.Context, seriesID string, seasons []SeasonResult, targets []EpisodeResult, structureKey string) error {
	if s.dbPool == nil {
		return nil
	}
	return catalog.RetryOnDeadlock(ctx, func() error {
		return s.renumberSeriesEpisodesOnce(ctx, seriesID, seasons, targets, structureKey)
	})
}

func (s *MetadataService) renumberSeriesEpisodesOnce(ctx context.Context, seriesID string, seasons []SeasonResult, targets []EpisodeResult, structureKey string) error {
	tx, err := s.dbPool.BeginTx(ctx, episodeOrderTxOptions)
	if err != nil {
		return fmt.Errorf("renumber: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR UPDATE`, seriesID); err != nil {
		return fmt.Errorf("renumber: lock series %s: %w", seriesID, err)
	}
	if err := s.checkEpisodeOrderCurrent(ctx, tx, seriesID); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `
		SELECT content_id, season_number, episode_number, tvdb_id, tmdb_id, imdb_id,
		       metadata_source = 'scanner_fallback', file_season_number, file_episode_number
		FROM episodes WHERE series_id = $1`, seriesID)
	if err != nil {
		return fmt.Errorf("renumber: list episodes of %s: %w", seriesID, err)
	}
	var existing []existingEpisode
	for rows.Next() {
		var row existingEpisode
		var tvdb, tmdb, imdb string
		var fileSeason, fileEpisode *int
		if err := rows.Scan(&row.ContentID, &row.Season, &row.Episode, &tvdb, &tmdb, &imdb, &row.Fallback, &fileSeason, &fileEpisode); err != nil {
			rows.Close()
			return fmt.Errorf("renumber: scan episode: %w", err)
		}
		if fileSeason != nil && fileEpisode != nil {
			row.File = &episodeSlot{*fileSeason, *fileEpisode}
		}
		row.IDs = map[string]string{contentid.ProviderTVDB: tvdb, contentid.ProviderTMDB: tmdb, contentid.ProviderIMDB: imdb}
		existing = append(existing, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("renumber: list episodes of %s: %w", seriesID, err)
	}
	plan := planEpisodeRenumber(existing, targets, structureKey, episodeStructureOf(ctx).fileNumbers)
	// A second merge can retire placeholders once the new numbers are
	// known. Take both batches' session locks together, as a show removal does.
	historyLocked := len(plan.Merges) > 0
	if historyLocked {
		if err := prepareEpisodeHistory(ctx, tx, seriesID, plan.Merges, existing); err != nil {
			return err
		}
	}
	// Duplicates go first: one may sit on the numbers a moving row takes.
	if err := applyEpisodeMerges(ctx, tx, seriesID, plan.Merges); err != nil {
		return err
	}
	if err := applyEpisodeRenumber(ctx, tx, seriesID, plan.Moves); err != nil {
		return err
	}
	listedSeasons := targetSeasonNumbers(seasons, targets)
	marked, err := markListedEpisodes(ctx, tx, seriesID, structureKey, listedSeasons, targets)
	if err != nil {
		return err
	}
	if marked > 0 {
		if err := catalog.RefreshSeriesAirDates(ctx, tx, []string{seriesID}); err != nil {
			return fmt.Errorf("renumber: refresh series air dates: %w", err)
		}
	}
	fileNumbers := episodeStructureOf(ctx).fileNumbers
	if fileNumbers {
		if err := writeEpisodeFileNumbers(ctx, tx, seriesID, structureKey, targets); err != nil {
			return err
		}
	}
	// Moved rows took their files along; files named by number go back to
	// the episode their names give. This also runs when nothing moved, so a
	// refresh repairs links an earlier order left behind.
	relinked, retired, err := s.relinkSeriesFiles(ctx, tx, seriesID, historyLocked)
	if err != nil {
		return err
	}
	pruned, err := pruneVacatedSeasons(ctx, tx, seriesID, listedSeasons, true)
	if err != nil {
		return err
	}
	changed := len(plan.Moves) > 0 || len(plan.Merges) > 0 || relinked > 0 || pruned > 0
	if !changed && marked == 0 && !fileNumbers {
		return nil
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("renumber: commit: %w", err)
	}
	if !changed {
		return nil
	}
	if len(plan.Merges) > 0 || relinked > 0 {
		s.enqueueOwnedEpisodeStills(ctx, seriesID)
	}
	slog.InfoContext(ctx, "metadata: renumbered episodes", "component", "metadata",
		"series_id", seriesID, "provider", structureKey, "moved", len(plan.Moves), "merged", len(plan.Merges),
		"files_relinked", relinked, "fallbacks_retired", retired, "seasons_pruned", pruned)
	return nil
}

// prepareEpisodeHistory locks files before sessions, as a playback stop
// does. A fresh statement then sees stops committed while we waited. A
// series-only play can depend on its file's old episode cutoff alone, so
// preserve that removal on the play before any file changes episode.
func prepareEpisodeHistory(ctx context.Context, tx pgx.Tx, seriesID string, merges []episodeMerge, existing []existingEpisode) error {
	sources := make([]string, 0, len(merges))
	for _, merge := range merges {
		sources = append(sources, merge.From)
	}
	for _, ep := range existing {
		if ep.Fallback {
			sources = append(sources, ep.ContentID)
		}
	}
	if _, err := tx.Exec(ctx, `
		SELECT 1 FROM media_files f
		WHERE f.episode_id = ANY($1::text[]) OR (f.content_id = $2 AND f.id IN (
			SELECT media_file_id FROM admin_playback_history
			WHERE media_item_id = $2 AND NOT history_removed
		))
		ORDER BY f.id FOR NO KEY UPDATE`, sources, seriesID); err != nil {
		return fmt.Errorf("renumber: lock episode files: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		WITH locked AS (
			SELECT h.session_id, h.media_item_id
			FROM admin_playback_history h
			WHERE h.media_item_id = ANY($1::text[]) OR (
				h.media_item_id = $2 AND NOT h.history_removed AND EXISTS (
					SELECT 1 FROM media_files f
					JOIN episodes e ON e.content_id = f.episode_id AND e.series_id = $2
					JOIN user_history_hidden_items c ON c.media_item_id = e.content_id
					WHERE f.id = h.media_file_id AND f.content_id = $2 AND f.extra_id IS NULL
					  AND c.user_id = h.user_id AND c.profile_id = h.profile_id
					  AND h.started_at <= COALESCE(c.removed_before, c.hidden_before)
				)
			)
			ORDER BY h.session_id FOR NO KEY UPDATE OF h
		)
		UPDATE admin_playback_history h SET history_removed = true
		FROM locked l WHERE l.session_id = h.session_id AND l.media_item_id = $2`, sources, seriesID); err != nil {
		return fmt.Errorf("renumber: preserve episode removals: %w", err)
	}
	return nil
}

// applyEpisodeMerges folds each duplicate row into the row of the same
// episode inside a READ COMMITTED transaction. Files keep the numbers their
// names give, and the duplicate's state and memberships follow its files.
func applyEpisodeMerges(ctx context.Context, tx pgx.Tx, seriesID string, merges []episodeMerge) error {
	if len(merges) == 0 {
		return nil
	}
	pairs := make([]reattribute.IDPair, len(merges))
	from, into := make([]string, len(merges)), make([]string, len(merges))
	for i, merge := range merges {
		pairs[i] = reattribute.IDPair{From: merge.From, To: merge.Into}
		from[i], into[i] = merge.From, merge.Into
	}
	if _, err := tx.Exec(ctx, `
		UPDATE media_files f SET episode_id = e.content_id
		FROM unnest($1::text[], $2::text[]) AS p(from_id, to_id)
		JOIN episodes e ON e.content_id = p.to_id AND e.series_id = $3
		WHERE f.episode_id = p.from_id`, from, into, seriesID); err != nil {
		return fmt.Errorf("renumber merge: relink files of %s: %w", seriesID, err)
	}
	// MovePairs merges the watched-state cutoffs too.
	if _, err := reattribute.MovePairs(ctx, tx, pairs); err != nil {
		return fmt.Errorf("renumber merge: move user state: %w", err)
	}
	for _, merge := range merges {
		if _, err := tx.Exec(ctx, `
			INSERT INTO episode_libraries (episode_id, media_folder_id)
			SELECT $2, media_folder_id FROM episode_libraries WHERE episode_id = $1
			ON CONFLICT DO NOTHING`,
			merge.From, merge.Into); err != nil {
			return fmt.Errorf("renumber merge: carry library membership of %s: %w", merge.From, err)
		}
		// The delete cascades to the duplicate's localizations. Text an admin
		// wrote or AI translated would not come back, so it moves unless the
		// surviving row has the admin's own; provider text returns on refresh.
		if _, err := tx.Exec(ctx, `
			INSERT INTO episode_localizations (episode_content_id, language, title, overview, overview_source)
			SELECT $2, language, title, overview, overview_source
			FROM episode_localizations
			WHERE episode_content_id = $1 AND overview_source IN ('manual', 'ai')
			ON CONFLICT (episode_content_id, language) DO UPDATE SET
				title = COALESCE(NULLIF(EXCLUDED.title, ''), episode_localizations.title),
				overview = EXCLUDED.overview,
				overview_source = EXCLUDED.overview_source,
				updated_at = now()
			WHERE episode_localizations.overview_source <> 'manual'
			  AND (EXCLUDED.overview_source = 'manual' OR COALESCE(episode_localizations.overview, '') = '')`,
			merge.From, merge.Into); err != nil {
			return fmt.Errorf("renumber merge: carry localizations of %s: %w", merge.From, err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM episodes WHERE content_id = $1 AND series_id = $2`,
			merge.From, seriesID); err != nil {
			return fmt.Errorf("renumber merge: delete duplicate %s: %w", merge.From, err)
		}
	}
	// Deleting episodes can lower the series' last air date.
	if err := catalog.RefreshSeriesAirDates(ctx, tx, []string{seriesID}); err != nil {
		return fmt.Errorf("renumber merge: %w", err)
	}
	return catalog.RecomputeSeriesEpisodeMembershipDenorms(ctx, tx, []string{seriesID})
}

// seriesFileLink is a present file of a series with the numbers its name
// gives (Numbered when the name has a season and an episode number) and the
// episode title it carries after them, if any.
type seriesFileLink struct {
	ID        int
	Path      string
	FolderID  int
	EpisodeID string
	Season    int
	Episode   int
	Numbered  bool
	Title     string
}

// fileRelink moves a file's link From one episode row To another; an empty
// To clears the link.
type fileRelink struct {
	FileID          int
	From, To        string
	Season, Episode int
}

// planFileRelinks points every number-named file at the row its numbers name
// in rows (slot → content ID). A renumber moves rows with their links, but a
// file named S02E01 is season 2 episode 1 of the order its name follows,
// whatever row carried it before. Files linked by air date or title keep
// their row. A file with no row at its numbers is unlinked, unless it sits on
// a fallback placeholder (its own episode until an order places it) or on an
// unplaced episode (one the file order lacks, file numbers -1, or one the
// order no longer lists), which no link pass could find again. A fallback row
// whose files all moved to one real episode merges into it.
func planFileRelinks(files []seriesFileLink, rows map[episodeSlot]string, fallback, unplaced map[string]bool) ([]fileRelink, []episodeMerge) {
	var relinks []fileRelink
	kept := make(map[string]bool)
	movedTo := make(map[string]map[string]bool)
	for _, file := range files {
		if !file.Numbered {
			if file.EpisodeID != "" {
				kept[file.EpisodeID] = true
			}
			continue
		}
		to, ok := rows[episodeSlot{file.Season, file.Episode}]
		if !ok && (fallback[file.EpisodeID] || unplaced[file.EpisodeID]) {
			to = file.EpisodeID
		}
		if to == file.EpisodeID {
			if to != "" {
				kept[to] = true
			}
			continue
		}
		relinks = append(relinks, fileRelink{FileID: file.ID, From: file.EpisodeID, To: to, Season: file.Season, Episode: file.Episode})
		if fallback[file.EpisodeID] {
			if movedTo[file.EpisodeID] == nil {
				movedTo[file.EpisodeID] = make(map[string]bool)
			}
			movedTo[file.EpisodeID][to] = true
		}
	}
	var merges []episodeMerge
	for from, targets := range movedTo {
		if kept[from] || len(targets) != 1 {
			continue
		}
		for into := range targets {
			if into != "" && !fallback[into] {
				merges = append(merges, episodeMerge{From: from, Into: into})
			}
		}
	}
	sort.Slice(merges, func(i, j int) bool { return merges[i].From < merges[j].From })
	return relinks, merges
}

// applyFileRelinks moves each file's link as planned inside tx and keeps the
// episode library memberships in step: the new episode joins the file's
// library, the old one leaves it when no other present file serves it there.
// A cleared link keeps the file's own numbers so the next link pass finds or
// creates its episode.
func applyFileRelinks(ctx context.Context, tx pgx.Tx, seriesID string, relinks []fileRelink) error {
	if len(relinks) == 0 {
		return nil
	}
	var oldIDs []string
	for _, relink := range relinks {
		var to any
		if relink.To != "" {
			to = relink.To
		}
		if _, err := tx.Exec(ctx, `
			UPDATE media_files SET episode_id = $2, season_number = $3, episode_number = $4, updated_at = now()
			WHERE id = $1 AND content_id = $5`,
			relink.FileID, to, relink.Season, relink.Episode, seriesID); err != nil {
			return fmt.Errorf("relink file %d: %w", relink.FileID, err)
		}
		if relink.To != "" {
			if _, err := tx.Exec(ctx, `
				INSERT INTO episode_libraries (episode_id, media_folder_id, first_seen_at, first_seen_scan_run_id)
				SELECT episode_id, media_folder_id, created_at, first_seen_scan_run_id
				FROM media_files WHERE id = $1 AND missing_since IS NULL
				ON CONFLICT (episode_id, media_folder_id) DO NOTHING`, relink.FileID); err != nil {
				return fmt.Errorf("relink file %d: library membership: %w", relink.FileID, err)
			}
		}
		if relink.From != "" {
			oldIDs = append(oldIDs, relink.From)
		}
	}
	if len(oldIDs) > 0 {
		if _, err := tx.Exec(ctx, `
			DELETE FROM episode_libraries el
			WHERE el.episode_id IN `+catalog.SpanReachSQL("$1::text[]")+`
			  AND `+catalog.NoServingEpisodeFileSQL, oldIDs); err != nil {
			return fmt.Errorf("relink files: drop stale library memberships: %w", err)
		}
	}
	if _, err := catalog.InsertSpannedEpisodeMemberships(ctx, tx, "mf.content_id = $1", seriesID); err != nil {
		return err
	}
	return catalog.RecomputeSeriesEpisodeMembershipDenorms(ctx, tx, []string{seriesID})
}

// loadSeriesFileLinks reads the series' present files inside tx with the
// numbers their names give.
func (s *MetadataService) loadSeriesFileLinks(ctx context.Context, tx interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}, seriesID string) ([]seriesFileLink, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, file_path, media_folder_id, COALESCE(episode_id, '')
		FROM media_files
		WHERE content_id = $1 AND missing_since IS NULL AND extra_id IS NULL
		ORDER BY id`, seriesID)
	if err != nil {
		return nil, fmt.Errorf("relink: list files of %s: %w", seriesID, err)
	}
	var files []*models.MediaFile
	for rows.Next() {
		file := &models.MediaFile{}
		if err := rows.Scan(&file.ID, &file.FilePath, &file.MediaFolderID, &file.EpisodeID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("relink: scan file: %w", err)
		}
		files = append(files, file)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("relink: list files of %s: %w", seriesID, err)
	}
	rootsByFolder, err := namingRootsOfFiles(ctx, tx, files)
	if err != nil {
		return nil, err
	}
	links := make([]seriesFileLink, 0, len(files))
	for _, file := range files {
		link := seriesFileLink{ID: file.ID, Path: file.FilePath, FolderID: file.MediaFolderID, EpisodeID: file.EpisodeID}
		if hints := naming.ParseFilename(file.FilePath, "series", rootsByFolder[file.MediaFolderID]...); hints != nil &&
			hints.SeasonKnown && hints.EpisodeNum > 0 && hints.AirDate == "" {
			link.Season, link.Episode, link.Numbered = hints.SeasonNum, hints.EpisodeNum, true
			link.Title = seriesFileTitle(file.FilePath, rootsByFolder[file.MediaFolderID]...)
		}
		links = append(links, link)
	}
	return links, nil
}

// absoluteNumberTitlePrefix is the absolute episode number that anime file
// names put between the season code and the title: S01E01 - 001 - Title.
var absoluteNumberTitlePrefix = regexp.MustCompile(`^\d{1,4}\s+-\s+`)

// seriesFileTitle is the episode title a number-named file carries after its
// numbers, without an absolute number in front, which would keep the title
// from matching its episode's.
func seriesFileTitle(path string, libraryRoots ...string) string {
	return absoluteNumberTitlePrefix.ReplaceAllString(extractEpisodeMatchTitle(path, libraryRoots...), "")
}

// relinkSeriesFiles points the series' number-named files at the episodes
// their names give and retires emptied fallback rows (planFileRelinks),
// inside tx, after the rows took their new numbers.
//
// A row the order no longer lists keeps the file numbers an earlier order gave
// it, so it names no file: it keeps its files only while no listed row's
// numbers name them (as an episode the file order lacks does). A scanner
// placeholder keeps its slot, since its file is what it stands in for, but a
// real episode named by the same numbers takes the slot from it.
func (s *MetadataService) relinkSeriesFiles(ctx context.Context, tx pgx.Tx, seriesID string, historyLocked bool) (int, int, error) {
	files, err := s.loadSeriesFileLinks(ctx, tx, seriesID)
	if err != nil || len(files) == 0 {
		return 0, 0, err
	}
	// Later rows win a slot: real episodes over placeholders, then rows with
	// file numbers of their own over rows named by their shown numbers.
	rows, err := tx.Query(ctx, `
		SELECT content_id, COALESCE(file_season_number, season_number),
		       COALESCE(file_episode_number, episode_number), metadata_source = 'scanner_fallback',
		       file_season_number = -1, unlisted
		FROM episodes WHERE series_id = $1
		ORDER BY metadata_source = 'scanner_fallback' DESC, file_season_number IS NOT NULL`, seriesID)
	if err != nil {
		return 0, 0, fmt.Errorf("relink: list episodes of %s: %w", seriesID, err)
	}
	slots := make(map[episodeSlot]string)
	fallback, unplaced := make(map[string]bool), make(map[string]bool)
	for rows.Next() {
		var id string
		var slot episodeSlot
		var isFallback, isUnlisted bool
		var isUnplaced *bool
		if err := rows.Scan(&id, &slot.season, &slot.episode, &isFallback, &isUnplaced, &isUnlisted); err != nil {
			rows.Close()
			return 0, 0, fmt.Errorf("relink: scan episode: %w", err)
		}
		if isUnlisted && !isFallback {
			unplaced[id] = true
			continue
		}
		slots[slot] = id
		if isFallback {
			fallback[id] = true
		}
		if isUnplaced != nil && *isUnplaced {
			unplaced[id] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("relink: list episodes of %s: %w", seriesID, err)
	}
	relinks, merges := planFileRelinks(files, slots, fallback, unplaced)
	if !historyLocked && len(relinks) > 0 {
		if err := prepareEpisodeHistory(ctx, tx, seriesID, merges, nil); err != nil {
			return 0, 0, err
		}
	}
	if err := applyFileRelinks(ctx, tx, seriesID, relinks); err != nil {
		return 0, 0, err
	}
	if err := applyEpisodeMerges(ctx, tx, seriesID, merges); err != nil {
		return 0, 0, err
	}
	return len(relinks), len(merges), nil
}

// pruneVacatedSeasons removes the series' season rows that the new order
// does not have (keep lists its season numbers) and that no episode is in any
// more, inside tx: an order with fewer seasons, or an absolute layout, leaves
// them behind empty. Seasons cascade to their episodes, so a row that still
// holds one stays. So does a season an admin customized (locked fields, an
// uploaded poster, a description of their own): switching back to an order
// that has it would not bring that work back. With keepPicked, so does a season
// a manual collection holds, since the delete would drop it from there for
// good; a synced collection gets it back at its next sync after an order has it
// again, which takes a schedule or a manual sync and, where used, the MDBList
// key. A season kept for a pick loses its air date until an order has it again:
// with one, it reads as an aired season whose episodes failed to load
// (catalog.ItemRepository.EpisodeMetadataIncomplete) and as a premiere on the
// calendar.
func pruneVacatedSeasons(ctx context.Context, tx pgx.Tx, seriesID string, keep []int32, keepPicked bool) (int64, error) {
	// Lock the seasons before looking for picks: one being saved is then seen,
	// and a later one finds no season.
	rows, err := tx.Query(ctx, `
		SELECT s.content_id FROM seasons s
		WHERE s.series_id = $1
		  AND NOT (s.season_number = ANY($2::int[]))
		  AND cardinality(s.locked_fields) = 0
		  AND NOT EXISTS (
			SELECT 1 FROM episodes e
			WHERE e.season_id = s.content_id
			   OR (e.series_id = s.series_id AND e.season_number = s.season_number)
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM series_custom_season_uploads u
			WHERE u.series_id = s.series_id AND u.path <> '' AND u.path = s.poster_path
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM season_localizations sl
			WHERE sl.season_content_id = s.content_id AND sl.overview_source = 'manual'
		  )
		ORDER BY s.content_id FOR UPDATE OF s`, seriesID, keep)
	if err != nil {
		return 0, fmt.Errorf("renumber: lock vacated seasons of %s: %w", seriesID, err)
	}
	vacated, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, fmt.Errorf("renumber: lock vacated seasons of %s: %w", seriesID, err)
	}
	if len(vacated) == 0 {
		return 0, nil
	}
	tag, err := tx.Exec(ctx, `
		DELETE FROM seasons s
		WHERE s.content_id = ANY($1::text[])
		  AND NOT ($2::boolean AND EXISTS (
			SELECT 1 FROM library_collection_items i
			JOIN library_collections c ON c.id = i.collection_id
			WHERE i.season_id = s.content_id AND c.collection_type = 'manual'
		  ))`, vacated, keepPicked)
	if err != nil {
		return 0, fmt.Errorf("renumber: prune vacated seasons of %s: %w", seriesID, err)
	}
	if tag.RowsAffected() < int64(len(vacated)) {
		if _, err := tx.Exec(ctx, `
			UPDATE seasons SET air_date = NULL, updated_at = now()
			WHERE content_id = ANY($1::text[]) AND air_date IS NOT NULL`, vacated); err != nil {
			return 0, fmt.Errorf("renumber: undate picked seasons of %s: %w", seriesID, err)
		}
	}
	return tag.RowsAffected(), nil
}

// targetSeasonNumbers lists the season numbers of the new order: the
// provider's seasons and every season an episode lands in.
func targetSeasonNumbers(seasons []SeasonResult, episodes []EpisodeResult) []int32 {
	seen := make(map[int]bool)
	var out []int32
	add := func(n int) {
		if !seen[n] && catalog.FitsPostgresInteger(n) {
			seen[n] = true
			out = append(out, int32(n)) //nolint:gosec // FitsPostgresInteger checked the range
		}
	}
	for _, season := range seasons {
		add(season.SeasonNumber)
	}
	for _, ep := range episodes {
		add(ep.SeasonNumber)
	}
	return out
}

// clearPreviousShowChildren empties, inside tx, the seasons and episodes the
// show seriesID named before a correction to a different one left on it. It
// deletes the episodes that came only from that show's provider (rows no file
// links or spans and no user state references), empties what the rest hold from it
// (catalog.ClearSeriesChildEditsTx), and then prunes the seasons left with no
// episode. The refresh that follows writes the new show's seasons and
// episodes; one it lists comes back at its numbers. A row with a file or user
// state stays, so nothing a user did is lost.
func clearPreviousShowChildren(ctx context.Context, tx pgx.Tx, seriesID string) error {
	tag, err := tx.Exec(ctx, `
		DELETE FROM episodes e
		WHERE e.series_id = $1
		  AND NOT EXISTS (SELECT 1 FROM media_files f WHERE f.episode_id = e.content_id)
		  AND NOT EXISTS (`+catalog.SpanningFilesSQL("e.content_id")+`)
		  AND NOT `+reattribute.HasUserStateSQL("e.content_id"), seriesID)
	if err != nil {
		return fmt.Errorf("correction: delete the previous show's episodes of %s: %w", seriesID, err)
	}
	if err := catalog.ClearSeriesChildEditsTx(ctx, tx, seriesID); err != nil {
		return err
	}
	// The locks are gone, so every season without an episode goes. So does a
	// hand-picked one: the pick named the previous show.
	if _, err := pruneVacatedSeasons(ctx, tx, seriesID, []int32{}, false); err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	// Deleting episodes can lower the series' last air date.
	return catalog.RecomputeSeriesEpisodeMembershipDenorms(ctx, tx, []string{seriesID})
}
