package portal

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requests/conditions"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

// Silo looks movies and series up itself. Titles of any other type come from
// the plugin, which finds them, names them and says how they are rated.

// types are the media types there can be requests of, with those the plugin
// took once and no longer does.
func (s *System) types() []string {
	return append([]string{contract.MediaMovie, contract.MediaSeries}, slices.Sorted(maps.Keys(s.MediaTypeNames))...)
}

// rated is a title with its rating, which counts for the types Silo does not
// look up.
type rated struct {
	title  *pluginv1.RequestTitle
	rating string
}

// withinLimits reports which titles are within the viewer's rating limit, in
// the order given. One whose rating is not known is within no limit.
func (s *Service) withinLimits(ctx context.Context, viewer Viewer, titles []rated) ([]bool, error) {
	var own []mediarequests.WatchlistKey
	for _, one := range titles {
		if requestsystem.LooksUp(one.title.GetMediaType()) {
			own = append(own, titleKey(one.title))
		}
	}
	var within map[mediarequests.WatchlistKey]bool
	var err error
	if len(own) > 0 {
		if within, err = s.access.WithinRatingLimits(ctx, viewer.Viewer, own); err != nil {
			return nil, err
		}
	}
	ratings := make([]string, len(titles))
	for i, one := range titles {
		ratings[i] = one.rating
	}
	var out []bool
	if len(own) < len(titles) {
		if out, err = s.access.WithinCeiling(ctx, viewer.Viewer, ratings...); err != nil {
			return nil, err
		}
	} else {
		out = make([]bool, len(titles))
	}
	for i, one := range titles {
		if requestsystem.LooksUp(one.title.GetMediaType()) {
			out[i] = within[titleKey(one.title)]
		}
	}
	return out, nil
}

// recordsWithin is withinLimits for requests, by the rating each was made with.
func (s *Service) recordsWithin(ctx context.Context, viewer Viewer, own reach, records []*pluginv1.RequestRecord) ([]bool, error) {
	titles := make([]rated, len(records))
	for i, record := range records {
		titles[i] = rated{record.GetTitle(), own.sources[record.GetId()].ContentRating}
	}
	return s.withinLimits(ctx, viewer, titles)
}

// wanted is the title of a create as Silo or the plugin knows it.
type wanted struct {
	title   *pluginv1.RequestTitle
	seasons []*pluginv1.RequestTitleSeason
	facts   *pluginv1.RequestTitleFacts
	source  requestsystem.Source
	known   conditions.Facts // what rules match it on
}

// titleToRequest checks that the viewer may ask for the title of a create, and
// returns it with what they hold.
func (s *Service) titleToRequest(ctx context.Context, system *System, viewer Viewer, action Action) (*wanted, held, error) {
	if !slices.Contains(system.MediaTypes, action.MediaType) {
		return nil, nil, ErrUnsupported
	}
	if !requestsystem.LooksUp(action.MediaType) {
		return s.foundTitle(ctx, system, viewer, action)
	}
	title, err := s.access.CheckTitleRequest(ctx, viewer.Viewer, mediarequests.MediaType(action.MediaType), action.TMDBID)
	if err != nil {
		return nil, nil, err
	}
	grants, err := s.mayRequest(ctx, system, viewer, action.MediaType)
	if err != nil {
		return nil, nil, err
	}
	// The built-in system finishes what it had open when the plugin took over.
	key := mediarequests.WatchlistKey{MediaType: title.MediaType, TMDBID: action.TMDBID}
	open, err := s.access.OpenTitles(ctx, []mediarequests.WatchlistKey{key})
	if err != nil {
		return nil, nil, err
	}
	if open[key] {
		return nil, nil, mediarequests.ErrAlreadyRequested
	}
	return &wanted{
		title: titleOf(title), seasons: seasonsOf(title), facts: factsOf(title), source: requestsystem.Source{PosterPath: title.PosterPath}, known: title.Facts,
	}, grants, nil
}

func (s *Service) mayRequest(ctx context.Context, system *System, viewer Viewer, mediaType string) (held, error) {
	grants, err := s.grants(ctx, system, viewer)
	if err == nil && !grants.has(mediaType, requestsystem.PermissionRequest) {
		err = ErrForbidden
	}
	return grants, err
}

// foundTitle has the plugin look the title up. What a client says about it is
// not to be relied on: its rating decides who may ask for it.
func (s *Service) foundTitle(ctx context.Context, system *System, viewer Viewer, action Action) (*wanted, held, error) {
	if err := s.access.CheckRequestAccess(ctx, viewer.Viewer); err != nil {
		return nil, nil, err
	}
	grants, err := s.mayRequest(ctx, system, viewer, action.MediaType)
	if err != nil {
		return nil, nil, err
	}
	match, err := lookUp(ctx, s.systems, system, &pluginv1.RequestTitle{MediaType: action.MediaType, ExternalIds: action.ExternalIDs}, viewer.Locale)
	if err != nil {
		return nil, nil, err
	}
	within, err := s.access.WithinCeiling(ctx, viewer.Viewer, match.GetContentRating())
	if err != nil {
		return nil, nil, err
	}
	if !within[0] {
		return nil, nil, ErrForbidden
	}
	return &wanted{title: match.GetTitle(), known: statedFacts(match.GetTitle(), match.GetContentRating()), source: requestsystem.Source{
		ImageURL: match.GetImageUrl(), ContentRating: match.GetContentRating(), AskedIDs: action.ExternalIDs,
	}}, grants, nil
}

// checkTitleAccess checks that the viewer may ask for more of a title they
// requested before.
func (s *Service) checkTitleAccess(ctx context.Context, viewer Viewer, title *pluginv1.RequestTitle, rating string) error {
	if key := titleKey(title); requestsystem.LooksUp(title.GetMediaType()) {
		return s.access.CheckTitleAccess(ctx, viewer.Viewer, key.MediaType, key.TMDBID)
	}
	if err := s.access.CheckRequestAccess(ctx, viewer.Viewer); err != nil {
		return err
	}
	within, err := s.access.WithinCeiling(ctx, viewer.Viewer, rating)
	if err == nil && !within[0] {
		err = ErrForbidden
	}
	return err
}

// lookUp has the plugin find a title of a type Silo does not look up.
func lookUp(ctx context.Context, systems Systems, system *System, asked *pluginv1.RequestTitle, locale string) (*pluginv1.RequestTitleMatch, error) {
	found, err := findTitles(ctx, systems, system, &pluginv1.FindRequestTitlesRequest{
		MediaType: asked.GetMediaType(), Locale: locale, By: &pluginv1.FindRequestTitlesRequest_Title{Title: asked},
	})
	if err != nil {
		return nil, err
	}
	at := slices.IndexFunc(found.GetTitles(), func(match *pluginv1.RequestTitleMatch) bool {
		return requestsystem.SameTitle(asked, match.GetTitle())
	})
	if at < 0 {
		return nil, mediarequests.ErrTitleUnavailable
	}
	return found.GetTitles()[at], nil
}

func findTitles(ctx context.Context, systems Systems, system *System, req *pluginv1.FindRequestTitlesRequest) (*pluginv1.FindRequestTitlesResponse, error) {
	plugin, err := systems.Plugin(ctx, system.Owner)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestsystem.ActTimeout)
	defer cancel()
	found, err := plugin.FindTitles(ctx, req)
	if err == nil {
		err = contract.ValidateFoundTitles(req.GetMediaType(), found)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", requestsystem.ErrPluginFailed, err)
	}
	return found, nil
}

// Match is a title a search found, with what its card says about requests.
type Match struct {
	*pluginv1.RequestTitleMatch
	Title
}

// Search has the plugin search the titles of a type Silo does not look up. It
// leaves out what is above the viewer's rating limit.
func (s *Service) Search(ctx context.Context, viewer Viewer, mediaType, query, pageToken string) ([]Match, string, error) {
	system, err := s.active(ctx)
	if err != nil {
		return nil, "", err
	}
	if requestsystem.LooksUp(mediaType) || !slices.Contains(system.MediaTypes, mediaType) {
		return nil, "", ErrUnsupported
	}
	if !system.Ready {
		return nil, "", ErrNotReady
	}
	if err := s.access.CheckRequestAccess(ctx, viewer.Viewer); err != nil {
		return nil, "", err
	}
	if _, err := s.mayRequest(ctx, system, viewer, mediaType); err != nil {
		return nil, "", err
	}
	found, err := findTitles(ctx, s.systems, system, &pluginv1.FindRequestTitlesRequest{
		MediaType: mediaType, Locale: viewer.Locale, PageToken: pageToken, By: &pluginv1.FindRequestTitlesRequest_Query{Query: query},
	})
	if err != nil {
		return nil, "", err
	}
	titles := make([]rated, len(found.GetTitles()))
	for i, match := range found.GetTitles() {
		titles[i] = rated{match.GetTitle(), match.GetContentRating()}
	}
	within, err := s.withinLimits(ctx, viewer, titles)
	if err != nil {
		return nil, "", err
	}
	cards, err := s.titles(ctx, system, viewer, titles)
	if err != nil {
		return nil, "", err
	}
	out := []Match{}
	for i, match := range found.GetTitles() {
		if within[i] {
			out = append(out, Match{match, cards[i]})
		}
	}
	return out, found.GetNextPageToken(), nil
}

func titleKey(title *pluginv1.RequestTitle) mediarequests.WatchlistKey {
	tmdb, _ := strconv.Atoi(title.GetExternalIds()["tmdb"])
	return mediarequests.WatchlistKey{MediaType: mediarequests.MediaType(title.GetMediaType()), TMDBID: tmdb}
}
