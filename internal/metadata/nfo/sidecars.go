package nfo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/metadata"
)

// The methods below implement metadata.LocalSidecarProvider. Each returns the
// sidecar files the matching provider method applies for the same request,
// found by the same lookups, so a change to any of them can be detected
// without restating the lookup rules elsewhere. MetadataErr is the lookup's
// error: no NFO applies, and one exists that cannot be read or sits on a
// share that is not there (metadata.ErrLocalMetadataUnavailable), so it may
// be the one that should apply.

// ItemSidecarPaths returns the NFO file GetMetadata reads and the artwork
// GetImages finds for an item.
func (p *Provider) ItemSidecarPaths(ctx context.Context, req metadata.MetadataRequest) metadata.LocalSidecars {
	mediaFiles, sidecarDirs := requestPaths(req)
	nfoPath, _, err := p.newLookup(ctx).findItemNFO(mediaFiles, sidecarDirs, req.ContentType)
	found := metadata.LocalSidecars{MetadataErr: err}
	if nfoPath != "" {
		found.Metadata = []string{nfoPath}
	}
	images, _ := p.GetImages(ctx, metadata.ImageRequest{
		ContentType:               req.ContentType,
		RepresentativeFilePath:    req.RepresentativeFilePath,
		AllGroupFilePaths:         req.AllGroupFilePaths,
		PrimarySidecarSearchPaths: req.PrimarySidecarSearchPaths,
	})
	for _, image := range images {
		if path, ok := artworkFile(image.URL); ok {
			found.Artwork = append(found.Artwork, path)
		}
	}
	return found
}

// artworkFingerprint matches the "?v=<size>-<mtime>" suffix the image cache
// may key a local artwork source on.
var artworkFingerprint = regexp.MustCompile(`\?v=\d+--?\d+$`)

// artworkFile returns the file an artwork source names. A source is a plain
// path or a file:// URL, which may end in a fingerprint; any other URL names
// no local file.
func artworkFile(source string) (string, bool) {
	if path, ok := strings.CutPrefix(source, "file://"); ok {
		return artworkFingerprint.ReplaceAllString(path, ""), true
	}
	if source == "" || strings.Contains(source, "://") {
		return "", false
	}
	return source, true
}

// SeasonSidecarPaths returns, per season number, the files GetSeasons
// applies: the season.nfo, the season poster, and the show's tvshow.nfo where
// it names the season or its poster. Every requested season has an
// entry, empty when it has no sidecars.
func (p *Provider) SeasonSidecarPaths(ctx context.Context, req metadata.SeasonsRequest) map[int]metadata.LocalSidecars {
	if (req.ContentType != "" && req.ContentType != typeSeries) || len(req.SeasonDirectoryPaths) == 0 {
		return nil
	}
	seriesRoots := compactNFOPaths(req.SeriesRootPaths)
	finder := newSidecarFinder(ctx)
	lookup := p.newLookup(ctx)
	showPath, show, showErr := lookup.findItemNFO(compactNFOPaths(req.ShowFilePaths), seriesRoots, typeSeries)
	out := make(map[int]metadata.LocalSidecars, len(req.SeasonDirectoryPaths))
	for number, dirs := range req.SeasonDirectoryPaths {
		dirs = compactNFOPaths(dirs)
		nfoPath, parsed, err := parseSeasonSidecar(ctx, lookup, dirs, req.ShowFilePaths, number)
		found := metadata.LocalSidecars{MetadataErr: keepReadErr(showErr, err)}
		if nfoPath != "" {
			found.Metadata = append(found.Metadata, nfoPath)
		}
		// The show's NFO counts only where it names the season or its poster,
		// as GetSeasons uses it; when it starts or stops doing so, the set of
		// files changes.
		showNames := show != nil && (parsed == nil || parsed.Title == "") && show.SeasonNames[number] != ""
		poster := finder.findSeasonPoster(dirs, seriesRoots, number)
		if poster == "" && show != nil && len(show.Art) > 0 {
			resolver := newArtResolver(finder, showPath, append(slices.Clone(seriesRoots), dirs...))
			if poster = firstArtSource(show.Art, artPoster, number, true, resolver); poster != "" {
				showNames = true
			}
		}
		if showNames {
			found.Metadata = append(found.Metadata, showPath)
		}
		if poster, ok := artworkFile(poster); ok {
			found.Artwork = []string{poster}
		}
		out[number] = found
	}
	return out
}

// The names inside a season folder that hold its poster, besides "poster".
const (
	seasonFolderName = "folder"
	seasonCoverName  = "cover"
)

// seasonPosterNames lists the sidecar names a season poster can have in tier
// order: the names inside the season folder, then the series-root names.
func seasonPosterNames(seasonNumber int) []string {
	names := []string{string(artPoster), seasonFolderName, seasonCoverName, fmt.Sprintf("season%02d-poster", seasonNumber)}
	if seasonNumber == 0 {
		names = append(names, "season-specials-poster")
	}
	return names
}

// SeasonArtworkViews implements metadata.LocalSidecarProvider: the poster walk
// GetSeasons runs for each requested season, with the poster's name tier and
// whether it was read cleanly. A show or season NFO that cannot be read leaves
// an empty poster slot unknown, because it may be the one that names the art.
// So does a season folder that holds none of the show's cataloged files (an
// unmounted share), whichever other folder answered.
func (p *Provider) SeasonArtworkViews(ctx context.Context, req metadata.SeasonsRequest) map[int]metadata.LocalArtworkView {
	if (req.ContentType != "" && req.ContentType != typeSeries) || len(req.SeasonDirectoryPaths) == 0 {
		return nil
	}
	seriesRoots := compactNFOPaths(req.SeriesRootPaths)
	finder := newSidecarFinder(ctx)
	lookup := p.newLookup(ctx)
	showPath, show, showErr := lookup.findItemNFO(compactNFOPaths(req.ShowFilePaths), seriesRoots, typeSeries)
	out := make(map[int]metadata.LocalArtworkView, len(req.SeasonDirectoryPaths))
	for number, dirs := range req.SeasonDirectoryPaths {
		dirs = compactNFOPaths(dirs)
		_, _, seasonErr := parseSeasonSidecar(ctx, lookup, dirs, req.ShowFilePaths, number)
		// A season folder that lost its media (an unmounted share) says nothing
		// about the season's art, and the NFO reads above drop its error once an
		// NFO parses in another folder. As for an item (itemMediaMissing), a
		// permission problem means the share is there.
		lostMedia := func(check func(dir string, files []string) error) bool {
			return slices.ContainsFunc(dirs, func(dir string) bool {
				err := check(dir, req.ShowFilePaths)
				return err != nil && !errors.Is(err, fs.ErrPermission)
			})
		}
		unmounted := lostMedia(lookup.folderMedia)
		mark := finder.faultMark()
		slot := metadata.LocalArtworkSlot{}
		var origin string
		tier := len(seasonPosterNames(number))
		poster := finder.findSeasonPoster(dirs, seriesRoots, number)
		walked := finder.faultedSince(mark)
		switch {
		case poster != "":
			tier = seasonPosterTier(poster, number)
			origin, _ = artworkFile(poster)
		case show != nil && len(show.Art) > 0:
			resolver := newArtResolver(finder, showPath, append(slices.Clone(seriesRoots), dirs...))
			if poster = firstArtSource(show.Art, artPoster, number, true, resolver); poster != "" {
				origin = showPath
			}
		}
		// A share that dropped while the walk ran showed it the empty
		// mountpoint, so the media is checked again from the filesystem, as the
		// item view does after its walk.
		unmounted = unmounted || lostMedia(confirmMounted)
		// A fault in the sidecar walk leaves the slot unknown, since a name it
		// could not reach may outrank the poster. A fault in an NFO reference
		// does so only when no reference resolved, as for an item. A folder that
		// lost its media does so whatever the walk found, since the poster that
		// outranks it may be there.
		slot.Known = !unmounted && !walked && (poster != "" || (!finder.faultedSince(mark) && showErr == nil && seasonErr == nil))
		if poster != "" {
			slot.Candidates = []metadata.LocalArtworkCandidate{{Source: poster, Tier: tier, Origin: origin}}
		}
		out[number] = metadata.LocalArtworkView{metadata.ArtworkSlotPoster: slot}
	}
	return out
}

// seasonPosterTier is the tier of a season poster file: its index among the
// names seasonPosterNames lists.
func seasonPosterTier(source string, seasonNumber int) int {
	path, _ := artworkFile(source)
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	names := seasonPosterNames(seasonNumber)
	if index := slices.Index(names, base); index >= 0 {
		return index
	}
	return len(names)
}

// EpisodeArtworkViews implements metadata.LocalSidecarProvider: the still walk
// GetEpisodes runs for each requested episode, with the still's name tier
// (<basename>-thumb, then <basename>, then the image the NFO names) and whether
// it was read cleanly.
func (p *Provider) EpisodeArtworkViews(ctx context.Context, req metadata.EpisodesRequest) map[int]metadata.LocalArtworkView {
	finder := newSidecarFinder(ctx)
	lookup := p.newLookup(ctx)
	showFiles := episodeShowFiles(req)
	seriesRoots := compactNFOPaths(req.SeriesRootPaths)
	out := make(map[int]metadata.LocalArtworkView, len(req.EpisodeFilePaths))
	for number, mediaPaths := range req.EpisodeFilePaths {
		mediaPaths = compactNFOPaths(mediaPaths)
		mark := finder.faultMark()
		nfoPath, parsed, thumb, err := findEpisodeSidecars(ctx, lookup, finder, mediaPaths, showFiles, req.SeasonNumber, number)
		walked := finder.faultedSince(mark)
		tier := 1
		origin := ""
		if thumb != "" {
			origin, _ = artworkFile(thumb)
			base := strings.ToLower(strings.TrimSuffix(filepath.Base(origin), filepath.Ext(origin)))
			if strings.HasSuffix(base, "-thumb") {
				tier = 0
			}
		}
		if thumb == "" && parsed != nil && len(parsed.Art) > 0 {
			folders := append(slices.Clone(seriesRoots), filepath.Dir(nfoPath))
			if thumb = firstArtSource(parsed.Art, artStill, 0, false, newArtResolver(finder, nfoPath, folders)); thumb != "" {
				tier, origin = 2, nfoPath
			}
		}
		// As for a season: a fault in an NFO reference leaves the slot unknown
		// only when no reference resolved.
		slot := metadata.LocalArtworkSlot{Known: !walked && (thumb != "" || (!finder.faultedSince(mark) && err == nil))}
		if thumb != "" {
			slot.Candidates = []metadata.LocalArtworkCandidate{{Source: thumb, Tier: tier, Origin: origin}}
		}
		out[number] = metadata.LocalArtworkView{metadata.ArtworkSlotStill: slot}
	}
	return out
}

// EpisodeSidecarPaths returns, per episode number of the requested season, the
// <basename>.nfo and still GetEpisodes applies: a thumb file, or the image
// the NFO names. Every requested episode has an entry, empty when it has no
// sidecars.
func (p *Provider) EpisodeSidecarPaths(ctx context.Context, req metadata.EpisodesRequest) map[int]metadata.LocalSidecars {
	finder := newSidecarFinder(ctx)
	lookup := p.newLookup(ctx)
	showFiles := episodeShowFiles(req)
	seriesRoots := compactNFOPaths(req.SeriesRootPaths)
	out := make(map[int]metadata.LocalSidecars, len(req.EpisodeFilePaths))
	for number, mediaPaths := range req.EpisodeFilePaths {
		mediaPaths = compactNFOPaths(mediaPaths)
		nfoPath, parsed, thumb, err := findEpisodeSidecars(ctx, lookup, finder, mediaPaths, showFiles, req.SeasonNumber, number)
		found := metadata.LocalSidecars{MetadataErr: err}
		if nfoPath != "" {
			found.Metadata = []string{nfoPath}
		}
		if thumb == "" && parsed != nil && len(parsed.Art) > 0 {
			folders := append(slices.Clone(seriesRoots), filepath.Dir(nfoPath))
			thumb = firstArtSource(parsed.Art, artStill, 0, false, newArtResolver(finder, nfoPath, folders))
		}
		if thumb, ok := artworkFile(thumb); ok {
			found.Artwork = []string{thumb}
		}
		out[number] = found
	}
	return out
}
