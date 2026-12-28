package channellogo

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// AdminLogoURLs signs, for an administrator's read of live channels, the
// logo each one's source names (Store.AdminCandidates): also for a channel
// with an uploaded logo, one turned off, one its source no longer lists,
// or one of a source that is off. It answers the shared store's URL for an
// image stored there that the viewers' read of the channel names too, else
// an administrator's URL of the route (signer.adminURL): an image only an
// administrator's read names is never handed out from the shared store,
// nor written to it. The logo of a source that is off is answered only
// when it is stored, on this server's disk or in the shared store: it is
// never fetched. A channel with none has no entry, and while live channels
// are off, when the route serves none, no channel has one. It reads the
// database once, twice when the shared store holds some of the images, and
// touches no network but the shared store's index.
func (s *Service) AdminLogoURLs(ctx context.Context, channelIDs []string) map[string]string {
	urls := map[string]string{}
	if s == nil || s.cache.Load() == nil || len(channelIDs) == 0 || !s.live() {
		return urls
	}
	reader, ok := s.cfg.Candidates.(AdminCandidateReader)
	if !ok {
		return urls
	}
	candidates, err := reader.AdminCandidates(ctx, channelIDs)
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Log.WarnContext(ctx, "TV images could not be read for an administrator", "component", "tv", "kind", s.cfg.Kind.Name, "error", err)
		}
		return urls
	}
	now := s.cfg.Now()
	views := make(map[string]channelView, len(channelIDs))
	var digests []string
	for _, id := range channelIDs {
		v := s.remember(adminView(id), candidates[id], now)
		views[id] = v
		digests = append(digests, v.digests...)
	}
	var stored map[string]StoredImage
	var viewed map[string]bool
	if s.shared != nil {
		stored = s.shared.stored(ctx, digests)
		viewed = s.viewed(ctx, channelIDs, views, stored, now)
	}
	type storedAs struct{ key, digest string }
	keys := map[string]storedAs{}
	var wanted []string
	for _, id := range channelIDs {
		v := views[id]
		for i, c := range v.candidates {
			digest := v.digests[i]
			row, inStore := stored[digest]
			if inStore && viewed[id+"\x00"+digest] {
				keys[id] = storedAs{row.Key, digest}
				wanted = append(wanted, row.Key)
				break
			}
			kept := inStore || s.stored(digest)
			if c.SourceOff && !kept {
				continue
			}
			if !c.SourceOff && s.fetcher.failedNow(digest, c) && !kept {
				continue
			}
			urls[id] = s.signer.adminURL(id, digest, now)
			break
		}
	}
	if len(wanted) > 0 {
		resolved := s.shared.resolve(ctx, wanted)
		for id, at := range keys {
			if u := resolved[at.key]; u != "" {
				urls[id] = u
			} else {
				// No URL from the store: the route reads it from the store.
				urls[id] = s.signer.adminURL(id, at.digest, now)
			}
		}
	}
	return urls
}

// viewed answers, of the channels whose admin view names an image the
// shared store holds, which of those images the viewers' read of the same
// channel names, keyed by channel and digest. It reads the database once,
// and not at all when the store holds none of them.
func (s *Service) viewed(ctx context.Context, channelIDs []string, views map[string]channelView, stored map[string]StoredImage,
	now time.Time) map[string]bool {
	var ids []string
	for _, id := range channelIDs {
		for _, digest := range views[id].digests {
			if _, ok := stored[digest]; ok {
				ids = append(ids, id)
				break
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	candidates, err := s.cfg.Candidates.Candidates(ctx, ids)
	if err != nil {
		// None is known to be the viewers': the route serves them all.
		return nil
	}
	viewed := map[string]bool{}
	for _, id := range ids {
		for _, digest := range s.remember(id, candidates[id], now).digests {
			viewed[id+"\x00"+digest] = true
		}
	}
	return viewed
}

// serveStored writes the image of a source that is off, or that failed a moment
// ago, as it is stored: on this server's disk, else read from the shared store into it, at any
// age, one read for each image however many requests ask for it at once.
// Its provider is never asked. ErrNotFound when neither has it, or it does
// not render; ErrNotReady when the store holds it but cannot hand it over
// now (an error, or no answer within waitForFetch), as for a fetch.
func (s *Service) serveStored(w http.ResponseWriter, r *http.Request, cache *diskCache, c Candidate, digest string, size int, exp int64) error {
	if s.serve(w, r, cache, c, digest, size, exp, nil) {
		return nil
	}
	if s.shared == nil {
		return ErrNotFound
	}
	read := s.storedReads.DoChan(digest, func() (any, error) {
		if cache.has(digest) {
			// A read that ended just before this one began stored it.
			return nil, nil
		}
		// Not the first caller's to stop: the others wait for it too.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), waitForFetch)
		defer cancel()
		return nil, s.fetcher.getStored(ctx, &job{digest: digest, candidate: c, storedOnly: true, queued: time.Now()})
	})
	select {
	case res := <-read:
		var fail *failure
		switch {
		case res.Err == nil:
		case errors.Is(res.Err, errNotStored), errors.As(res.Err, &fail) && fail.permanent:
			return ErrNotFound
		default:
			return ErrNotReady
		}
	case <-r.Context().Done():
		return ErrNotReady
	}
	if s.serve(w, r, cache, c, digest, size, exp, nil) {
		return nil
	}
	return ErrNotFound
}
