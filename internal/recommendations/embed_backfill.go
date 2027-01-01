package recommendations

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/recommendations/embeddings"
)

const (
	// embeddingBackfillBatchSize is how many items one embedding API call
	// carries.
	embeddingBackfillBatchSize = 10

	// embeddingTextStaleQuotaPerRun bounds how many text-stale items the
	// text-staleness pass re-embeds in one run. It is also the page size of
	// that pass's candidate scan.
	embeddingTextStaleQuotaPerRun = 200

	// maxConsecutiveEmbedFailures ends a run once this many items in a row
	// fail to embed one at a time: the provider is down, not the items. Inputs
	// the provider refuses do not count.
	maxConsecutiveEmbedFailures = 3

	// embedProbeText is embedded when a run's first refused input comes
	// before anything is stored, and again after maxRefusalsBeforeProbe
	// inputs in a row are refused, to tell refused inputs from a provider
	// that refuses every input. The admin connection check sends the same
	// text.
	embedProbeText = "silo connection test"

	// maxRefusalsBeforeProbe is how many inputs in a row the provider may
	// refuse, with nothing stored and no probe in between, before the run
	// probes it again: a provider whose key is revoked mid-run (Gemini
	// answers a bad key with 400) looks like it refuses each input.
	maxRefusalsBeforeProbe = 3

	// An item whose text the provider rejects is retried shortened to
	// embedRetryRunes, then to embedRetryShortRunes, when the text is longer
	// than embedRetryRunes. Local models with a short input window (Ollama,
	// TEI) reject long texts instead of truncating them.
	embedRetryRunes      = 600
	embedRetryShortRunes = 300
)

// EmbedCounts counts the items one embedding run handled.
type EmbedCounts struct {
	// Embedded counts the items whose vector was stored.
	Embedded int `json:"embedded"`
	// Truncated counts the embedded items the provider accepted only after
	// their text was shortened.
	Truncated int `json:"truncated"`
	// Failed counts items whose embed call or write failed. The next run
	// retries them.
	Failed int `json:"failed"`
	// Skipped counts items whose input the provider refused, as too long or
	// invalid, at every length tried. Items the catch-up pass holds back
	// because the provider refused the same text earlier are not counted.
	Skipped int `json:"skipped"`
}

// EmbedAll embeds items that are missing embeddings or have stale canonical
// text, in two passes:
//
//   - Pass 1 (cheap): drain every missing or model-stale item via the
//     ItemsNeedingEmbedding cursor. This query is a single LEFT JOIN with no
//     item_people LATERAL joins, so active backfill (lots of brand-new items)
//     stays cheap. The cursor advances past each page, so an item that fails to
//     embed or store is retried on the next run rather than stalling the page.
//   - Pass 2 (expensive): only once Pass 1 has drained, page through
//     ListEmbeddingTextCandidates for items embedded with the current model
//     whose canonical text has drifted (for example a cast change), until
//     embeddingTextStaleQuotaPerRun of them are confirmed in Go or the scan
//     ends. Detecting drift rebuilds each row's text in SQL with the
//     item_people LATERAL joins, which is why Pass 1 goes first.
//
// Coverage-first tradeoff: when Pass 1 does not drain (a provider limit or the
// deadline stops it), Pass 2 is skipped, so new items get covered before
// text-changed ones are refreshed.
//
// A run that attempted items and stored none of them returns an error, unless
// the provider only refused their inputs.
func (e *Engine) EmbedAll(ctx context.Context) (EmbedCounts, error) {
	return e.embed(ctx, nil, true)
}

// EmbedMissing runs Pass 1 of EmbedAll only: it embeds items that have no
// embedding or one from another model. The worker runs it every few minutes,
// so newly matched items get embeddings without waiting for the nightly run.
// It skips items whose unchanged text the provider refused since this
// server's last EmbedAll.
func (e *Engine) EmbedMissing(ctx context.Context) (EmbedCounts, error) {
	return e.embed(ctx, nil, false)
}

// ErrNoEmbeddingProvider ends an embedding run on a server whose
// recommendations have no embedding provider and model chosen.
var ErrNoEmbeddingProvider = errors.New("no embedding provider is chosen; choose one on Recommendations")

// embed runs EmbedAll, or EmbedMissing without includeTextStale. With held,
// the embeddings job's cluster lock, the run stops with errJobLockLost before
// storing vectors once held's session has closed: another server's run or an
// embeddings reset may hold the lock by then.
func (e *Engine) embed(ctx context.Context, held clusterLock, includeTextStale bool) (EmbedCounts, error) {
	if !e.embeddingConfigured() {
		return EmbedCounts{}, ErrNoEmbeddingProvider
	}
	b := e.newBackfill()
	b.held = held
	err := b.run(ctx, includeTextStale)
	return b.counts, err
}

// NeedsEmbedding reports whether any item has no embedding or one from
// another model.
func (e *Engine) NeedsEmbedding(ctx context.Context) (bool, error) {
	// With nothing to embed with, the catch-up stays idle rather than
	// failing every few minutes; the nightly run reports the missing provider.
	if !e.embeddingConfigured() {
		return false, nil
	}
	model := e.cfg.EmbeddingModel
	if lock, err := e.repo.GetEmbeddingLock(ctx); err != nil {
		return false, err
	} else if lock != nil && SameEmbeddingModel(lock.Model, model) {
		model = lock.Model
	}
	ids, err := e.repo.ItemsNeedingEmbedding(ctx, model, "", 1)
	if err != nil {
		return false, err
	}
	return len(ids) > 0, nil
}

func (e *Engine) newBackfill() *embedBackfill {
	return &embedBackfill{
		db:      e.repo,
		client:  e.embClient,
		baseURL: e.cfg.EmbeddingBaseURL,
		model:   e.cfg.EmbeddingModel,
		load:    e.loadEmbeddingItems,
		refused: e.refusedEmbeds,
		// Favorites, watchlist and progress in a store outside Postgres are
		// out of the stale mark's reach, so stored items mark every profile.
		signalsOutsidePostgres: e.signalReader().storeIsSeparate(),
	}
}

// refusedEmbedInputs records the items whose embedding text the provider
// refused at every length, with a hash of that text. Pass 1 skips an item
// while its text still hashes the same, so the catch-up pass does not resend
// a refused text every few minutes. EmbedAll clears the record first and
// retries them all, and so does any run that finds a different embedding
// lock than the record was made under, such as none after an embeddings
// reset. The record is held in memory: each server's Engine keeps its own,
// and a restart clears it. A nil record remembers nothing.
type refusedEmbedInputs struct {
	mu    sync.Mutex
	texts map[string][sha256.Size]byte
	// lock is the embedding lock the record was made under; nil for none.
	lock *EmbeddingLock
}

func newRefusedEmbedInputs() *refusedEmbedInputs {
	return &refusedEmbedInputs{texts: map[string][sha256.Size]byte{}}
}

func (r *refusedEmbedInputs) add(itemID, text string) {
	if r == nil {
		return
	}
	hash := sha256.Sum256([]byte(text))
	r.mu.Lock()
	defer r.mu.Unlock()
	r.texts[itemID] = hash
}

// has reports whether the provider refused itemID with this text.
func (r *refusedEmbedInputs) has(itemID, text string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	hash, ok := r.texts[itemID]
	r.mu.Unlock()
	return ok && hash == sha256.Sum256([]byte(text))
}

// hasID reports whether the provider refused itemID's text, whatever that
// text was.
func (r *refusedEmbedInputs) hasID(itemID string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.texts[itemID]
	return ok
}

func (r *refusedEmbedInputs) remove(itemID string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.texts, itemID)
}

// useLock clears the record when lock differs from the one it was made
// under: an embeddings reset, or a model change, makes every refusal worth
// retrying. lock is nil when none is stored.
func (r *refusedEmbedInputs) useLock(lock *EmbeddingLock) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	sameLock := r.lock == nil && lock == nil || r.lock != nil && lock != nil && *r.lock == *lock
	if sameLock {
		return
	}
	clear(r.texts)
	r.lock = nil
	if lock != nil {
		saved := *lock
		r.lock = &saved
	}
}

func (r *refusedEmbedInputs) reset() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.texts)
}

// loadEmbeddingItems loads items with their cast and crew, which the
// embedding text includes.
func (e *Engine) loadEmbeddingItems(ctx context.Context, ids []string) ([]*models.MediaItem, error) {
	items, err := e.itemRepo.GetByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	peopleMap, err := e.personRepo.ListForItems(ctx, ids)
	if err != nil {
		slog.WarnContext(ctx, "failed to hydrate item people for embeddings", "component", "recommendations", "error", err)
		return items, nil
	}
	for _, item := range items {
		if people, ok := peopleMap[item.ContentID]; ok {
			item.People = people
		}
	}
	return items, nil
}

// embeddingStore is the part of Repo the embedding backfill uses.
type embeddingStore interface {
	embeddingLockReader
	SetEmbeddingLock(ctx context.Context, lock EmbeddingLock) error
	ItemsNeedingEmbedding(ctx context.Context, currentModel, afterID string, limit int) ([]string, error)
	ListEmbeddingTextCandidates(ctx context.Context, afterID, currentModel string, limit int) ([]EmbeddingTextCandidate, error)
	UpsertEmbedding(ctx context.Context, itemID string, embedding []float32, model, canonicalText string) error
	UpsertEmbeddings(ctx context.Context, model string, writes []EmbeddingWrite) error
	MarkProfilesStaleForItems(ctx context.Context, itemIDs []string) (int64, error)
	MarkAllProfilesStale(ctx context.Context) (int64, error)
	HasEmbeddingsFromModel(ctx context.Context, model string) (bool, error)
}

const (
	// signalsStaleBatch is how many stored items a run collects before it
	// marks the profiles with signals on them stale. Each mark checks every
	// taste profile, so it runs per batch rather than per embedding chunk.
	signalsStaleBatch = 500
	// signalsStaleTimeout bounds one of those marks.
	signalsStaleTimeout = time.Minute
)

type embeddingLockReader interface {
	GetEmbeddingLock(ctx context.Context) (*EmbeddingLock, error)
}

// embedBackfill is one embedding run. It is not safe for concurrent use.
type embedBackfill struct {
	db      embeddingStore
	client  embedder
	baseURL string
	model   string
	// load returns the items to embed, with the people their text names.
	load func(ctx context.Context, ids []string) ([]*models.MediaItem, error)
	// refused records the inputs the provider refused, across runs.
	refused *refusedEmbedInputs
	// signalsOutsidePostgres is set when profiles' favorites, watchlist and
	// progress live in a user store outside Postgres, where the item-based
	// stale mark cannot see them.
	signalsOutsidePostgres bool
	// held is the embeddings job's cluster lock, or nil for a run outside the
	// job.
	held clusterLock
	// sink stores the vectors of a run that embeds something other than
	// library items; nil stores library items (ensureLock, writeItem). The
	// batch loop and its stop rules are the same either way.
	sink embedSink

	counts EmbedCounts
	// lock is the embedding lock once this run has read or written it.
	lock *EmbeddingLock
	// consecutiveFailures counts the items in a row whose single-item embed
	// failed for a reason other than a refused input.
	consecutiveFailures int
	// lastErr is the newest per-item failure other than a refused input.
	lastErr error
	// probed records that the provider embedded embedProbeText in this run.
	probed bool
	// unconfirmed lists the items refused since the last stored vector or
	// successful probe. A failed probe shows the provider was down for them,
	// so they are counted as failures and not remembered as refused.
	unconfirmed []string
	// stored lists the items stored since profiles with signals on them were
	// last marked stale. With signalsOutsidePostgres it keeps only the first,
	// since the mark covers every profile whatever was stored.
	stored []string
}

// embedSink stores the vectors an embedding run produces for one kind of
// title, keyed by the IDs the run was given.
type embedSink interface {
	// checkVector returns an error, which ends the run, when vector cannot
	// be stored under the embedding lock.
	checkVector(ctx context.Context, vector []float32) error
	// write stores one vector with its canonical text. A failure is counted
	// and the run goes on.
	write(ctx context.Context, id string, vector []float32, canonicalText string) error
}

func (b *embedBackfill) run(ctx context.Context, includeTextStale bool) error {
	lock, err := checkEmbeddingLockConfig(ctx, b.db, b.model)
	if err != nil {
		return err
	}
	if lock != nil {
		// Stored vectors keep the lock's name for the model, so a provider
		// that spells it with a vendor prefix does not re-embed every item.
		b.model = lock.Model
	}
	b.refused.useLock(lock)
	// The vectors stored are committed, however the run ends.
	defer b.markSignalsStale(context.WithoutCancel(ctx))
	if includeTextStale {
		// The full run retries every input refused since the last one.
		b.refused.reset()
	}
	if err := b.embedMissing(ctx); err != nil {
		return err
	}
	if includeTextStale {
		if err := b.embedTextStale(ctx); err != nil {
			return err
		}
	}
	if err := b.lockImportedEmbeddings(ctx); err != nil {
		return err
	}
	return b.noneStoredError()
}

// noneStoredError returns the error of a run that tried items and stored none
// of them for a reason other than refused inputs, or nil.
func (b *embedBackfill) noneStoredError() error {
	if b.counts.Embedded == 0 && b.lastErr != nil {
		return fmt.Errorf("embedding run stored none of the %d items it tried: %w", b.counts.Failed+b.counts.Skipped, b.lastErr)
	}
	return nil
}

// embedMissing is Pass 1: items with no embedding or one from another model.
func (b *embedBackfill) embedMissing(ctx context.Context) error {
	afterID := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ids, err := b.db.ItemsNeedingEmbedding(ctx, b.model, afterID, embeddingBackfillBatchSize)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		afterID = ids[len(ids)-1]

		items, err := b.load(ctx, ids)
		if err != nil {
			return fmt.Errorf("get items for embedding: %w", err)
		}
		toEmbed := make([]string, 0, len(items))
		texts := make([]string, 0, len(items))
		for _, item := range items {
			text := embeddings.BuildEmbeddingText(item)
			if b.refused.has(item.ContentID, text) {
				continue
			}
			toEmbed = append(toEmbed, item.ContentID)
			texts = append(texts, text)
		}
		if err := b.embedBatch(ctx, toEmbed, texts); err != nil {
			return err
		}
	}
}

// embedTextStale is Pass 2: items embedded with the current model whose
// canonical text no longer matches BuildEmbeddingText. The SQL copy of the
// text builder can disagree with Go, so each page is re-checked in Go and the
// scan moves past the rows it skips; rows that only look stale in SQL cannot
// hold back the real ones behind them.
func (b *embedBackfill) embedTextStale(ctx context.Context) error {
	quota := embeddingTextStaleQuotaPerRun
	afterID := ""
	for quota > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		candidates, err := b.db.ListEmbeddingTextCandidates(ctx, afterID, b.model, embeddingTextStaleQuotaPerRun)
		if err != nil {
			return err
		}
		if len(candidates) == 0 {
			return nil
		}
		afterID = candidates[len(candidates)-1].MediaItemID

		ids := make([]string, 0, len(candidates))
		stored := make(map[string]EmbeddingTextCandidate, len(candidates))
		for _, candidate := range candidates {
			ids = append(ids, candidate.MediaItemID)
			stored[candidate.MediaItemID] = candidate
		}
		items, err := b.load(ctx, ids)
		if err != nil {
			return fmt.Errorf("get items for embedding: %w", err)
		}
		staleItems := make([]string, 0, len(items))
		staleTexts := make([]string, 0, len(items))
		for _, item := range items {
			text := embeddings.BuildEmbeddingText(item)
			candidate := stored[item.ContentID]
			if embeddingTextNeedsRefresh(candidate.Model, candidate.CanonicalText, text, b.model) {
				staleItems = append(staleItems, item.ContentID)
				staleTexts = append(staleTexts, text)
			}
		}
		if len(staleItems) > quota {
			staleItems, staleTexts = staleItems[:quota], staleTexts[:quota]
		}
		if err := b.embedBatch(ctx, staleItems, staleTexts); err != nil {
			return err
		}
		// An item the provider refused uses none of the quota: the walk moves
		// past it, so refused items at the front cannot starve the rest.
		for i, itemID := range staleItems {
			if !b.refused.has(itemID, staleTexts[i]) {
				quota--
			}
		}
		if len(candidates) < embeddingTextStaleQuotaPerRun {
			return nil
		}
	}
	return nil
}

func embeddingTextNeedsRefresh(storedModel, storedCanonicalText, generatedCanonicalText, currentModel string) bool {
	return storedModel != currentModel || storedCanonicalText != generatedCanonicalText
}

// embedBatch embeds and stores items (parallel itemIDs/texts slices), in calls
// of embeddingBackfillBatchSize. A failed batch call falls back to one call
// per item, so one item the provider rejects does not block the rest.
//
// It returns an error that ends the run when the provider will not serve it
// (a limit, rejected credentials, an unreachable host, repeated failures, or
// a refusal of every input), when a vector cannot be stored under the
// embedding lock, or when ctx ends. Other per-item failures are counted and
// the item is retried next run; an item whose input the provider refused is
// recorded in b.refused instead.
func (b *embedBackfill) embedBatch(ctx context.Context, itemIDs, texts []string) error {
	for start := 0; start < len(itemIDs); start += embeddingBackfillBatchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Marking every profile each batch would keep them all stale, and
		// rebuilt by the sweep, for the whole run, so that mark waits for
		// the run's end.
		if len(b.stored) >= signalsStaleBatch && !b.signalsOutsidePostgres {
			b.markSignalsStale(ctx)
		}
		end := min(start+embeddingBackfillBatchSize, len(itemIDs))
		chunkIDs, chunkTexts := itemIDs[start:end], texts[start:end]

		vectors, err := b.client.Embed(ctx, chunkTexts)
		if err == nil && len(vectors) != len(chunkTexts) {
			err = fmt.Errorf("embedding API returned %d vectors for %d inputs", len(vectors), len(chunkTexts))
		}
		if err != nil {
			if stop := runStopError(ctx, err); stop != nil {
				return stop
			}
			slog.WarnContext(ctx, "batch embed failed, falling back to single-item mode", "component", "recommendations", "error", err, "batch_size", len(chunkIDs))
			if err := b.embedEach(ctx, chunkIDs, chunkTexts); err != nil {
				return err
			}
			continue
		}

		b.consecutiveFailures = 0
		if err := b.checkHeld(ctx); err != nil {
			return err
		}
		if err := b.saveChunk(ctx, chunkIDs, vectors, chunkTexts); err != nil {
			return err
		}
	}
	return nil
}

// checkHeld returns errJobLockLost once the session holding b.held has
// closed. A run without a held lock is never stopped.
func (b *embedBackfill) checkHeld(ctx context.Context) error {
	if b.held == nil {
		return nil
	}
	return b.held.Check(ctx)
}

// markSignalsStale marks stale the taste profiles with signals on the items
// stored since the last call. A refresh that ran before those items had
// vectors left them out of the taste vector, and an embeddings reset leaves
// every profile without one; the stale sweep rebuilds them. With signals in a
// user store outside Postgres, which a single small installation uses, it
// marks every profile, once when the run ends. A failure is logged: the
// nightly taste run rebuilds every profile anyway.
func (b *embedBackfill) markSignalsStale(ctx context.Context) {
	if len(b.stored) == 0 {
		return
	}
	ids := b.stored
	b.stored = nil
	ctx, cancel := context.WithTimeout(ctx, signalsStaleTimeout)
	defer cancel()
	var marked int64
	var err error
	if b.signalsOutsidePostgres {
		marked, err = b.db.MarkAllProfilesStale(ctx)
	} else {
		marked, err = b.db.MarkProfilesStaleForItems(ctx, ids)
	}
	if err != nil {
		slog.WarnContext(ctx, "marking profiles stale after storing embeddings failed", "component", "recommendations", "items", len(ids), "error", err)
		return
	}
	if marked > 0 {
		slog.InfoContext(ctx, "embeddings stored: taste profiles marked stale", "component", "recommendations", "items", len(ids), "profiles", marked)
	}
}

// embedEach embeds and stores items one call at a time.
func (b *embedBackfill) embedEach(ctx context.Context, itemIDs, texts []string) error {
	for i, itemID := range itemIDs {
		if err := ctx.Err(); err != nil {
			return err
		}
		vector, limit, err := b.embedOne(ctx, texts[i])
		if err != nil {
			if stop := runStopError(ctx, err); stop != nil {
				return stop
			}
			// A refused input says nothing about the provider: it is skipped
			// and is not a failure, so permanently refused items at the head
			// of the backlog cannot stop every run. That includes the 5xx a
			// local model answers an over-long input with, which the
			// shortened retries also got.
			if embeddings.InputRefused(err) {
				b.counts.Skipped++
				b.refused.add(itemID, texts[i])
				b.unconfirmed = append(b.unconfirmed, itemID)
				if err := b.checkProviderAcceptsInput(ctx); err != nil {
					return err
				}
				slog.WarnContext(ctx, "skipping item, provider refused its text", "component", "recommendations", "item_id", itemID, "error", err)
				continue
			}
			b.lastErr = err
			b.counts.Failed++
			b.consecutiveFailures++
			slog.WarnContext(ctx, "skipping item, embed failed", "component", "recommendations", "item_id", itemID, "error", err)
			if b.consecutiveFailures >= maxConsecutiveEmbedFailures {
				return providerUnavailable(err)
			}
			// The batch call already failed; when the first item alone fails
			// too and nothing has been stored, the provider may not be
			// working. Embedding embedProbeText tells an outage from an item
			// the provider cannot embed, which would otherwise end every run
			// at the head of the backlog.
			if i == 0 && b.counts.Embedded == 0 && !b.probed {
				if _, probeErr := b.embedText(ctx, embedProbeText); probeErr != nil {
					if stop := runStopError(ctx, probeErr); stop != nil {
						return stop
					}
					return providerUnavailable(err)
				}
				b.probed = true
			}
			continue
		}

		b.consecutiveFailures = 0
		// Store the full text, not the shortened one: Pass 2 compares the
		// stored text with the full text and would otherwise re-embed the
		// item on every run.
		if err := b.checkHeld(ctx); err != nil {
			return err
		}
		saved, err := b.save(ctx, itemID, vector, texts[i])
		if err != nil {
			return err
		}
		if saved && limit > 0 {
			b.counts.Truncated++
			slog.WarnContext(ctx, "embedded item from shortened text", "component", "recommendations", "item_id", itemID, "runes", utf8.RuneCountInString(texts[i]), "limit", limit)
		}
	}
	return nil
}

// embedOne embeds one text. When the provider rejects it and the text is
// longer than embedRetryRunes, it retries with the text shortened to
// embedRetryRunes, then embedRetryShortRunes. limit is the length that
// succeeded, or 0 for the full text.
func (b *embedBackfill) embedOne(ctx context.Context, text string) (vector []float32, limit int, err error) {
	vector, err = b.embedText(ctx, text)
	// Only a refused input is worth sending shortened; after any other
	// failure a shortened vector would be stored under the full text and
	// never refreshed.
	if err == nil || !embeddings.InputRefused(err) || runStopError(ctx, err) != nil || utf8.RuneCountInString(text) <= embedRetryRunes {
		return vector, 0, err
	}
	for _, runes := range []int{embedRetryRunes, embedRetryShortRunes} {
		vector, err = b.embedText(ctx, embeddings.TruncateRunes(text, runes))
		if err == nil {
			return vector, runes, nil
		}
		if !embeddings.InputRefused(err) || runStopError(ctx, err) != nil {
			break
		}
	}
	return nil, 0, err
}

func (b *embedBackfill) embedText(ctx context.Context, text string) ([]float32, error) {
	vectors, err := b.client.Embed(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vectors) != 1 {
		return nil, fmt.Errorf("embedding API returned %d vectors for 1 input", len(vectors))
	}
	return vectors[0], nil
}

// checkProviderAcceptsInput is called after a refused input. It embeds
// embedProbeText when the run has stored nothing and not probed yet, or when
// maxRefusalsBeforeProbe inputs in a row were refused since the last stored
// vector or probe. When the probe fails too, the provider refuses every
// input (Gemini answers a bad API key with 400): the unconfirmed refusals
// become failures, retried next run, and the returned error ends the run.
func (b *embedBackfill) checkProviderAcceptsInput(ctx context.Context) error {
	firstCheck := !b.probed && b.counts.Embedded == 0
	if !firstCheck && len(b.unconfirmed) < maxRefusalsBeforeProbe {
		return nil
	}
	if _, err := b.embedText(ctx, embedProbeText); err != nil {
		for _, itemID := range b.unconfirmed {
			b.refused.remove(itemID)
		}
		b.counts.Skipped -= len(b.unconfirmed)
		b.counts.Failed += len(b.unconfirmed)
		b.unconfirmed = nil
		if stop := runStopError(ctx, err); stop != nil {
			return stop
		}
		return providerUnavailable(err)
	}
	b.probed = true
	b.unconfirmed = nil
	return nil
}

// save stores one item's vector with canonicalText. It returns an error, which
// ends the run, when the vector does not fit the embedding lock. A failed
// write is counted and logged, and saved is false.
func (b *embedBackfill) save(ctx context.Context, itemID string, vector []float32, canonicalText string) (saved bool, err error) {
	check, write := b.ensureLock, b.writeItem
	if b.sink != nil {
		check, write = b.sink.checkVector, b.sink.write
	}
	if err := check(ctx, vector); err != nil {
		return false, fmt.Errorf("embed item %s: %w", itemID, err)
	}
	if err := write(ctx, itemID, vector, canonicalText); err != nil {
		b.counts.Failed++
		b.lastErr = err
		slog.WarnContext(ctx, "skipping item, store failed", "component", "recommendations", "item_id", itemID, "error", err)
		return false, nil
	}
	b.recordStored()
	return true, nil
}

// saveChunk stores one embedding call's vectors (parallel to itemIDs and
// texts) as save would store each, in one write. A sink stores them one at a
// time. Each vector is checked
// against the embedding lock first, in order; when one does not fit, the
// vectors before it are stored and the error ends the run. When the write
// fails, each item is stored on its own, so one bad row costs only its item.
func (b *embedBackfill) saveChunk(ctx context.Context, itemIDs []string, vectors [][]float32, texts []string) error {
	if b.sink != nil {
		for i, itemID := range itemIDs {
			if _, err := b.save(ctx, itemID, vectors[i], texts[i]); err != nil {
				return err
			}
		}
		return nil
	}
	var lockErr error
	writes := make([]EmbeddingWrite, 0, len(itemIDs))
	for i, itemID := range itemIDs {
		if err := b.ensureLock(ctx, vectors[i]); err != nil {
			lockErr = fmt.Errorf("embed item %s: %w", itemID, err)
			break
		}
		writes = append(writes, EmbeddingWrite{ItemID: itemID, Embedding: vectors[i], CanonicalText: texts[i]})
	}
	if len(writes) == 0 {
		return lockErr
	}
	err := b.db.UpsertEmbeddings(ctx, b.model, writes)
	if err == nil {
		for _, w := range writes {
			b.recordStored()
			b.queueStaleMark(w.ItemID)
		}
		return lockErr
	}
	slog.WarnContext(ctx, "storing embedding batch failed, storing items one at a time", "component", "recommendations", "error", err, "batch_size", len(writes))
	for _, w := range writes {
		if _, err := b.save(ctx, w.ItemID, w.Embedding, w.CanonicalText); err != nil {
			return err
		}
	}
	return lockErr
}

// recordStored counts an item whose vector was stored.
func (b *embedBackfill) recordStored() {
	b.counts.Embedded++
	b.unconfirmed = nil
}

// writeItem stores a library item's vector and queues the item for the stale
// mark.
func (b *embedBackfill) writeItem(ctx context.Context, itemID string, vector []float32, canonicalText string) error {
	if err := b.db.UpsertEmbedding(ctx, itemID, vector, b.model, canonicalText); err != nil {
		return err
	}
	b.queueStaleMark(itemID)
	return nil
}

// queueStaleMark adds a library item to those markSignalsStale looks up.
func (b *embedBackfill) queueStaleMark(itemID string) {
	if !b.signalsOutsidePostgres || len(b.stored) == 0 {
		b.stored = append(b.stored, itemID)
	}
}

// lockImportedEmbeddings writes the embedding lock for vectors a catalog
// import stored. The import never writes it, since a bundle records neither
// the base URL nor the source dimensions, and once every item has a vector no
// run stores one to write it from, so semantic search, which follows the
// locked model, would stay off. It embeds embedProbeText once to learn the
// configured provider's dimensions. A run that stored a vector, or found a
// lock, has nothing to do.
func (b *embedBackfill) lockImportedEmbeddings(ctx context.Context) error {
	if b.lock != nil || b.counts.Embedded > 0 {
		return nil
	}
	lock, err := b.db.GetEmbeddingLock(ctx)
	if err != nil {
		return fmt.Errorf("load embedding lock: %w", err)
	}
	if lock != nil {
		b.lock = lock
		return nil
	}
	imported, err := b.db.HasEmbeddingsFromModel(ctx, b.model)
	if err != nil || !imported {
		return err
	}
	vector, err := b.embedText(ctx, embedProbeText)
	if err != nil {
		if stop := runStopError(ctx, err); stop != nil {
			return stop
		}
		return providerUnavailable(err)
	}
	return b.ensureLock(ctx, vector)
}

// ensureLock checks vector against the embedding lock, writing the lock from
// it when none exists. A vector that cannot be stored never writes the lock,
// so a model with unusable output cannot pin the installation to itself.
func (b *embedBackfill) ensureLock(ctx context.Context, vector []float32) error {
	if err := checkStorableVector(vector); err != nil {
		return err
	}
	if b.lock == nil {
		lock, err := b.db.GetEmbeddingLock(ctx)
		if err != nil {
			return fmt.Errorf("load embedding lock: %w", err)
		}
		if lock == nil {
			lock = &EmbeddingLock{
				BaseURL:           b.baseURL,
				Model:             b.model,
				SourceDimensions:  len(vector),
				StorageDimensions: CanonicalEmbeddingDimensions,
			}
			if err := b.db.SetEmbeddingLock(ctx, *lock); err != nil {
				return err
			}
		}
		b.lock = lock
	}
	return b.lock.Validate(b.model, len(vector))
}

// checkStorableVector rejects a vector the embeddings table cannot hold.
func checkStorableVector(vector []float32) error {
	switch n := len(vector); {
	case n == 0:
		return errors.New("embedding model returned an empty vector")
	case n > CanonicalEmbeddingDimensions:
		return fmt.Errorf("embedding model returns %d dimensions; Silo stores at most %d", n, CanonicalEmbeddingDimensions)
	}
	return nil
}

// checkEmbeddingLockConfig fails when an embedding lock exists for another
// model.
func checkEmbeddingLockConfig(ctx context.Context, store embeddingLockReader, model string) (*EmbeddingLock, error) {
	lock, err := store.GetEmbeddingLock(ctx)
	if err != nil {
		return nil, fmt.Errorf("load embedding lock: %w", err)
	}
	if lock == nil {
		return nil, nil
	}
	return lock, lock.ValidateConfig(model)
}

// runStopError returns the error that ends the run after a failed embed call,
// or nil when the run can go on without that call.
func runStopError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, errJobLockLost) {
		return err
	}
	// A provider limit will not improve by splitting the batch.
	if isQuotaError(err) {
		return fmt.Errorf("embedding batch stopped: %w", err)
	}
	if embeddings.Unavailable(err) {
		return providerUnavailable(err)
	}
	return nil
}

func providerUnavailable(err error) error {
	return fmt.Errorf("embedding provider unavailable: %w", err)
}

// isQuotaError identifies provider limits that should stop this backfill run:
// a spent quota, a rate limit that outlasted the retries, or a retry delay too
// long to wait for.
func isQuotaError(err error) bool {
	var limitErr *embeddings.RateLimitError
	if errors.As(err, &limitErr) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "insufficient_quota") ||
		strings.Contains(msg, "exceeded your current quota") ||
		strings.Contains(msg, "billing")
}
