package scanbench

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
	sdkruntime "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
)

// The stub metadata plugins are this same binary, started by the real plugin
// host under another name. They answer as the TMDB and TVDB plugins do: the
// same fields, similar reply sizes, one upstream request where the real plugin
// sends one, and a cache where it has one. An upstream request here is a wait.

const (
	stubPluginPrefix  = "silo-plugin-scanbench-"
	stubPluginVersion = "1.0.0"
	stubConfigKey     = "scanbench"
	providerTVDB      = "tvdb"
	// stubStatsType asks Search for the plugin's counters. Going through an
	// ordinary call keeps the plugin protocol unchanged.
	stubStatsType = "scanbench-stats"
	stubReload    = "reload" // read a changed catalog first
	stubForget    = "forget" // drop the replies kept first
)

// ProviderTiming is how long a stub provider's upstream requests take.
type ProviderTiming struct {
	// Median is the median wait. Waits follow a log-normal distribution whose
	// value depends only on the request, so both sides of a comparison wait
	// equally long for the same request, whatever order they ask in.
	Median time.Duration `json:"median"`
	// Spread is the distribution's sigma. Zero makes every wait equal.
	Spread float64 `json:"spread"`
	// Rate is how many upstream requests TMDB's plugin sends a second at most,
	// 40 in the real one. TVDB's sends a quarter of that, also as the real one
	// does. Zero is unlimited.
	Rate float64 `json:"rate,omitempty"`
}

const maxProviderWait = 10 * time.Second

func (t ProviderTiming) wait(seed uint64, slug, request string) time.Duration {
	if t.Median <= 0 {
		return 0
	}
	factor := math.Exp(t.Spread * titleRand(seed, "wait", slug, request).NormFloat64())
	return min(time.Duration(float64(t.Median)*factor), maxProviderWait)
}

type stubConfig struct {
	Slug    string         `json:"slug"`
	Catalog string         `json:"catalog"`
	Seed    uint64         `json:"seed"`
	Timing  ProviderTiming `json:"timing"`
}

type stubStats struct {
	Upstream map[string]int64 `json:"upstream"`
	CPUMS    float64          `json:"cpu_ms"`
}

// RunStubPluginIfRequested serves a stub plugin and never returns when the
// plugin host started this process as one.
func RunStubPluginIfRequested() {
	slug, ok := strings.CutPrefix(filepath.Base(os.Args[0]), stubPluginPrefix)
	if !ok {
		return
	}
	server := &stubServer{slug: slug}
	sdkruntime.ServeManifestWithOptions(stubManifest(slug), stubPluginVersion,
		sdkruntime.CapabilityServers{MetadataProvider: server, ImageResolver: server},
		sdkruntime.WithConfigure(server.configure))
	os.Exit(0)
}

func stubManifest(slug string) []byte {
	data, err := json.Marshal(map[string]any{
		"plugin_id": "silo.scanbench." + slug, "version": stubPluginVersion, "checksum": "__CHECKSUM__", "silo_api_version": "v1",
		"supported_platforms": []map[string]string{
			{"os": "linux", "arch": "amd64"}, {"os": "linux", "arch": "arm64"},
			{"os": "darwin", "arch": "amd64"}, {"os": "darwin", "arch": "arm64"},
		},
		"capabilities": []map[string]any{
			{"type": "metadata_provider.v1", "id": slug, "display_name": slug, "description": "Benchmark stub."},
			{"type": "image_resolver.v1", "id": slug, "display_name": slug, "description": "Benchmark stub.",
				"metadata": map[string]any{"schemes": []string{slug}, "priority": 100}},
		},
	})
	if err != nil {
		panic(err) // Only plain values above.
	}
	return data
}

func loadStubManifest(slug string) (*pluginv1.PluginManifest, error) {
	return manifest.LoadWithChecksum(stubManifest(slug), stubPluginVersion)
}

type stubServer struct {
	pluginv1.UnimplementedMetadataProviderServer
	pluginv1.UnimplementedImageResolverServer

	slug    string
	cfg     stubConfig
	limiter *rate.Limiter
	byTitle map[string][]*stubTitle
	byID    map[int]*stubTitle
	cross   map[string]*stubTitle // the other databases' IDs

	flights singleflight.Group
	mu      sync.Mutex
	caches  map[string]*replyCache
	counts  map[string]*atomic.Int64
}

func (s *stubServer) configure(_ context.Context, entries []*pluginv1.ConfigEntry) error {
	for _, e := range entries {
		if e.GetKey() != stubConfigKey {
			continue
		}
		data, err := e.GetValue().MarshalJSON()
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &s.cfg); err != nil {
			return err
		}
	}
	s.limiter = rate.NewLimiter(rate.Inf, 1)
	if limit := s.cfg.Timing.Rate; limit > 0 {
		if s.slug == providerTVDB {
			limit /= 4
		}
		s.limiter = rate.NewLimiter(rate.Limit(limit), int(max(limit, 1)))
	}
	s.forget()
	s.counts = make(map[string]*atomic.Int64)
	return s.reload()
}

// reload reads the titles again. The parity check adds titles between passes.
func (s *stubServer) reload() error {
	byTitle, byID, cross := make(map[string][]*stubTitle), make(map[int]*stubTitle), make(map[string]*stubTitle)
	f, err := os.Open(s.cfg.Catalog)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		t := new(stubTitle)
		if err := json.Unmarshal(lines.Bytes(), t); err != nil {
			return err
		}
		key := titleKey(t.Kind, t.Title)
		byTitle[key] = append(byTitle[key], t)
		byID[s.id(t)] = t
		if t.Tie {
			r := rivalOf(t)
			byID[s.id(r)] = r
		}
		for name, id := range allIDs(t) {
			cross[t.Kind+"|"+name+"|"+id] = t
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byTitle, s.byID, s.cross = byTitle, byID, cross
	return lines.Err()
}

func titleKey(kind, title string) string {
	return kind + "|" + strings.Join(strings.Fields(strings.ToLower(title)), " ")
}

// rivalOf is the other film a tied title shares its name and year with.
func rivalOf(t *stubTitle) *stubTitle {
	rival := *t
	rival.TMDB, rival.TVDB, rival.Tie = t.TMDB+500_000_000, 0, false
	return &rival
}

func (s *stubServer) id(t *stubTitle) int {
	if s.slug == providerTVDB {
		return t.TVDB
	}
	return t.TMDB
}

// ownID returns this provider's ID, which a request can name in two places.
func (s *stubServer) ownID(id string, ids *structpb.Struct) string {
	return cmp.Or(id, ids.GetFields()[s.slug].GetStringValue())
}

func allIDs(t *stubTitle) map[string]string {
	ids := map[string]string{providerTMDB: strconv.Itoa(t.TMDB), "imdb": fmt.Sprintf("tt%08d", t.TMDB)}
	if t.TVDB > 0 {
		ids[providerTVDB] = strconv.Itoa(t.TVDB)
	}
	return ids
}

func (s *stubServer) forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.caches = newReplyCaches(s.slug)
}

// cached stands for one HTTP request whose reply the real plugin keeps.
// Concurrent callers share it, and one that gives up doesn't stop the others.
func (s *stubServer) cached(ctx context.Context, name, kind, key string, size int) error {
	answer := s.flights.DoChan(kind+":"+key, func() (any, error) {
		ctx := context.WithoutCancel(ctx)
		s.mu.Lock()
		cache := s.caches[name]
		hit := cache.has(key, time.Now())
		s.mu.Unlock()
		if hit {
			return nil, nil
		}
		if err := s.upstream(ctx, kind, key); err != nil {
			return nil, err
		}
		s.mu.Lock()
		cache.keep(key, size, time.Now())
		s.mu.Unlock()
		return nil, nil
	})
	select {
	case shared := <-answer:
		return shared.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// upstream stands for one HTTP request of the real plugin.
func (s *stubServer) upstream(ctx context.Context, kind, key string) error {
	s.mu.Lock()
	n := s.counts[kind]
	if n == nil {
		n = new(atomic.Int64)
		s.counts[kind] = n
	}
	s.mu.Unlock()
	n.Add(1)
	if err := s.limiter.Wait(ctx); err != nil {
		return err
	}
	return sleepContext(ctx, s.cfg.Timing.wait(s.cfg.Seed, s.slug, kind+":"+key))
}

func (s *stubServer) find(kind, own string, ids *structpb.Struct) *stubTitle {
	s.mu.Lock()
	defer s.mu.Unlock()
	if own = s.ownID(own, ids); own != "" {
		id, _ := strconv.Atoi(own)
		if t := s.byID[id]; t != nil && t.Kind == kind {
			return t
		}
		return nil
	}
	for _, name := range []string{"imdb", providerTMDB, providerTVDB} {
		if id := ids.GetFields()[name].GetStringValue(); id != "" {
			return s.cross[kind+"|"+name+"|"+id]
		}
	}
	return nil
}

func (s *stubServer) Search(ctx context.Context, req *pluginv1.SearchMetadataRequest) (*pluginv1.SearchMetadataResponse, error) {
	kind := req.GetItemType()
	if kind == stubStatsType {
		return s.stats(req.GetQuery())
	}
	if s.slug == providerTVDB && kind != kindSeries {
		return &pluginv1.SearchMetadataResponse{}, nil
	}
	ids := req.GetProviderIds().GetFields()
	own := ids[s.slug].GetStringValue()
	if own != "" || ids["imdb"].GetStringValue() != "" || ids[providerTMDB].GetStringValue() != "" || ids[providerTVDB].GetStringValue() != "" {
		t := s.find(kind, own, req.GetProviderIds())
		if own == "" {
			// Not the message's own text: its spacing differs between two builds.
			if err := s.upstream(ctx, "find", kind+fmt.Sprint(req.GetProviderIds().AsMap())); err != nil {
				return nil, err
			}
		}
		if t == nil {
			return &pluginv1.SearchMetadataResponse{}, s.unknown(ctx, "detail", kind, own)
		}
		if err := s.detail(ctx, t); err != nil {
			return nil, err
		}
		return &pluginv1.SearchMetadataResponse{Results: []*pluginv1.ProviderSearchResult{s.result(t, true)}}, nil
	}
	return s.searchTitle(ctx, kind, req.GetQuery(), int(req.GetYear()))
}

func (s *stubServer) searchTitle(ctx context.Context, kind, query string, year int) (*pluginv1.SearchMetadataResponse, error) {
	search := func(y int) error { return s.upstream(ctx, "search", fmt.Sprint(titleKey(kind, query), "|", y)) }
	if s.slug == providerTVDB {
		// TVDB's search takes no year.
		if err := search(0); err != nil {
			return nil, err
		}
	} else if err := search(year); err != nil {
		return nil, err
	}
	s.mu.Lock()
	found := slices.Clone(s.byTitle[titleKey(kind, query)])
	s.mu.Unlock()
	if s.slug == providerTMDB && year > 1 {
		// TMDB filters by year, and the plugin asks for the years beside it
		// when no result carries the title.
		exact := slices.DeleteFunc(slices.Clone(found), func(t *stubTitle) bool { return t.Year != year })
		if len(exact) == 0 {
			if err := errors.Join(search(year-1), search(year+1)); err != nil {
				return nil, err
			}
			found = slices.DeleteFunc(found, func(t *stubTitle) bool { return t.Year < year-1 || t.Year > year+1 })
		} else {
			found = exact
		}
	}
	res := new(pluginv1.SearchMetadataResponse)
	for _, t := range found {
		res.Results = append(res.Results, s.result(t, s.slug == providerTVDB))
		if t.Tie {
			res.Results = append(res.Results, s.result(rivalOf(t), false))
		}
		// Real searches also return titles that only contain the words.
		for i := range 2 + int(10*t.Weight) {
			near := *t
			near.TMDB += 600_000_000 + i*1_000_000
			near.TVDB += 600_000_000 + i*1_000_000
			near.Title += [...]string{" Returns", " Rising", " Forever", " Begins", " Revisited", " Untold"}[i%6]
			near.Year -= 3 + i
			res.Results = append(res.Results, s.result(&near, s.slug == providerTVDB))
		}
	}
	return res, nil
}

func (s *stubServer) stats(first string) (*pluginv1.SearchMetadataResponse, error) {
	switch first {
	case stubReload:
		if err := s.reload(); err != nil {
			return nil, err
		}
	case stubForget:
		s.forget()
	}
	out := stubStats{Upstream: make(map[string]int64)}
	s.mu.Lock()
	for kind, n := range s.counts {
		out.Upstream[kind] = n.Load()
	}
	s.mu.Unlock()
	out.CPUMS = cpuMS(syscall.RUSAGE_SELF)
	data, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return &pluginv1.SearchMetadataResponse{Results: []*pluginv1.ProviderSearchResult{{Overview: string(data)}}}, nil
}

// unknown asks for something the provider doesn't have, which costs a request
// each time: no plugin keeps an error. Without an ID it has nothing to ask for.
func (s *stubServer) unknown(ctx context.Context, request, kind, id string) error {
	if id == "" {
		return nil
	}
	if err := s.upstream(ctx, request, kind+"|"+id); err != nil {
		return err
	}
	return status.Errorf(codes.NotFound, "%s has no %s %s", s.slug, kind, id)
}

func (s *stubServer) detail(ctx context.Context, t *stubTitle) error {
	return s.cached(ctx, t.Kind, "detail", fmt.Sprint(t.Kind, "|", s.id(t)), t.replySize())
}

// season asks for the episodes of one season. TVDB lists a whole series at
// once, and a series in another language a second time for its translations.
func (s *stubServer) season(ctx context.Context, t *stubTitle, number int) error {
	id, exists := strconv.Itoa(s.id(t)), number >= 1 && number <= len(t.Seasons)
	if s.slug == providerTMDB {
		if !exists {
			return s.unknown(ctx, "episodes", "season", id+":"+strconv.Itoa(number))
		}
		return s.cached(ctx, cachedEpisodes, "episodes", id+":"+strconv.Itoa(number), t.Seasons[number-1]*replyPerEpisode)
	}
	if err := s.cached(ctx, cachedEpisodes, "episodes", id, 0); err != nil || !exists || !t.Foreign {
		return err
	}
	return s.cached(ctx, cachedEpisodes, "episodes", id+":translated", 0)
}

func stringsStruct(values map[string]string) *structpb.Struct {
	out := &structpb.Struct{Fields: make(map[string]*structpb.Value, len(values))}
	for k, v := range values {
		out.Fields[k] = structpb.NewStringValue(v)
	}
	return out
}

func (s *stubServer) ids(t *stubTitle, complete bool) map[string]string {
	if complete {
		return allIDs(t)
	}
	return map[string]string{s.slug: strconv.Itoa(s.id(t))}
}

func (s *stubServer) result(t *stubTitle, complete bool) *pluginv1.ProviderSearchResult {
	r := &pluginv1.ProviderSearchResult{
		ProviderId: strconv.Itoa(s.id(t)), ItemType: t.Kind, Title: t.Title, OriginalTitle: t.Title, Year: int32(t.Year), //nolint:gosec // A year.
		Overview: s.text(t, "overview", 320), ProviderIds: stringsStruct(s.ids(t, complete)), ImageUrl: s.art("poster", t, 0),
		TitleLanguage: "en", OriginalLanguage: "en",
	}
	if t.Foreign {
		r.OriginalTitle, r.OriginalLanguage = foreignTitle(t), "de"
	}
	return r
}

func foreignTitle(t *stubTitle) string { return "Die " + t.Title + " Geschichte" }

func (s *stubServer) art(role string, t *stubTitle, parts ...int) string {
	return fmt.Sprintf("%s://%s/%016x.jpg", s.slug, role, titleRand(s.cfg.Seed, role, t.Kind, s.id(t), parts).Uint64())
}

var stubWords = strings.Fields(`after a an and arrives before begins between beyond brother carries city comes community dark
	daughter discovers distant every faces falls family father finds forces friend ghost hears heart home hope journey keeps
	last leads leaves light lives long looking lost memory mother mysterious must never night old only past people promise
	quiet remains return river road secret sets sister small stranger stories struggle summer takes tells the their through
	time together town truth turns uncover unexpected until village war what when while who winter with woman world years young`)

// text returns about size bytes of prose that depends only on the title.
func (s *stubServer) text(t *stubTitle, purpose string, size int, parts ...any) string {
	r := titleRand(s.cfg.Seed, append([]any{purpose, t.Kind, t.TMDB}, parts...)...)
	var b strings.Builder
	for b.Len() < size {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(stubWords[r.IntN(len(stubWords))])
	}
	return b.String()
}

var stubLanguages = strings.Fields(`de-DE fr-FR es-ES es-MX it-IT pt-BR pt-PT nl-NL sv-SE da-DK nb-NO fi-FI pl-PL cs-CZ sk-SK
	hu-HU ro-RO bg-BG el-GR tr-TR ru-RU uk-UA he-IL ar-SA fa-IR hi-IN th-TH vi-VN id-ID ms-MY ko-KR ja-JP zh-CN zh-TW zh-HK
	hr-HR sr-RS sl-SI et-EE lv-LV lt-LT ca-ES eu-ES gl-ES is-IS ka-GE`)

func (s *stubServer) people(t *stubTitle, r *rand.Rand) []*pluginv1.PersonRecord {
	person := func(kind, character string, order int) *pluginv1.PersonRecord {
		// Squaring makes some people appear in many titles.
		id := int(r.Float64() * r.Float64() * 400_000)
		name := titleAdjectives[id%len(titleAdjectives)] + " " + titlePlaces[id/7%len(titlePlaces)] + " " + strconv.Itoa(id)
		p := &pluginv1.PersonRecord{Name: name, Kind: kind, Character: character, SortOrder: int32(order), //nolint:gosec // At most a few dozen.
			PhotoPath: fmt.Sprintf("%s://profile/%08x.jpg", s.slug, id)}
		if s.slug == providerTVDB {
			p.TvdbId = strconv.Itoa(id + 1)
		} else {
			p.TmdbId = strconv.Itoa(id + 1)
		}
		return p
	}
	var out []*pluginv1.PersonRecord
	for i := range min(6+int(40*t.Weight), 20) {
		out = append(out, person("actor", titleNouns[r.IntN(len(titleNouns))], i))
	}
	out = append(out, person("director", "", 0), person("writer", "", 0))
	for range 1 + int(12*t.Weight) {
		out = append(out, person("producer", "", 0))
	}
	return out
}

func (s *stubServer) GetMetadata(ctx context.Context, req *pluginv1.GetMetadataRequest) (*pluginv1.GetMetadataResponse, error) {
	t := s.find(req.GetItemType(), req.GetProviderId(), req.GetProviderIds())
	if t == nil {
		return nil, cmp.Or(s.unknown(ctx, "detail", req.GetItemType(), s.ownID(req.GetProviderId(), req.GetProviderIds())),
			status.Errorf(codes.NotFound, "%s knows no such %s", s.slug, req.GetItemType()))
	}
	if err := s.detail(ctx, t); err != nil {
		return nil, err
	}
	r := titleRand(s.cfg.Seed, "detail", s.slug, t.Kind, t.TMDB)
	item := &pluginv1.MetadataItem{
		ProviderId: strconv.Itoa(s.id(t)), ItemType: t.Kind, Title: t.Title, OriginalTitle: t.Title, Year: int32(t.Year), //nolint:gosec // A year.
		Overview: s.text(t, "overview", 320), Tagline: s.text(t, "tagline", 40), ProviderIds: stringsStruct(allIDs(t)),
		Genres:           []string{[]string{"Drama", "Comedy", "Thriller", "Adventure"}[r.IntN(4)], []string{"Mystery", "Family", "Crime"}[r.IntN(3)]},
		OriginalLanguage: "en", Countries: []string{"US"}, ContentRating: []string{"PG", "PG-13", "R"}[r.IntN(3)],
		TitleAliasesComplete: true, TitleLanguage: "en", PosterPath: s.art("poster", t, 0),
	}
	if t.Foreign {
		item.OriginalTitle, item.OriginalLanguage = foreignTitle(t), "de"
		item.TitleAliases = append(item.TitleAliases, &pluginv1.TitleAlias{Title: foreignTitle(t), Language: "de", Kind: "original"})
	}
	for i := range int(20 * t.Weight) {
		item.TitleAliases = append(item.TitleAliases, &pluginv1.TitleAlias{Title: fmt.Sprint(t.Title, " Alternate ", i), Kind: "alternate"})
	}
	for _, lang := range stubLanguages[:2+int(float64(len(stubLanguages)-2)*t.Weight)] {
		item.LocalizedTitles = append(item.LocalizedTitles, &pluginv1.LocalizedTitle{Title: t.Title + " " + lang, Language: lang})
		item.LocalizedDescriptions = append(item.LocalizedDescriptions, &pluginv1.LocalizedDescription{
			Overview: s.text(t, "overview", 450, lang), Tagline: s.text(t, "tagline", 40, lang), Language: lang})
	}
	item.People = s.people(t, r)
	keywords := make([]any, 0, 30)
	for range 3 + int(20*t.Weight) {
		keywords = append(keywords, stubWords[r.IntN(len(stubWords))])
	}
	if t.Kind == kindMovie {
		item.Runtime = int32(80 + r.IntN(80)) //nolint:gosec // Below 160.
		item.ReleaseDate = fmt.Sprintf("%d-06-15", t.Year)
		item.BackdropPath = s.art("backdrop", t, 0)
		item.Studios = []string{"Studio " + titlePlaces[r.IntN(len(titlePlaces))], "Studio " + titlePlaces[r.IntN(len(titlePlaces))]}
		for i := range int(15 * t.Weight) {
			item.Videos = append(item.Videos, &pluginv1.VideoRecord{ProviderKey: fmt.Sprintf("%x-%d", t.TMDB, i), Kind: "trailer", Site: "youtube",
				SiteKey: fmt.Sprintf("v%x%d", t.TMDB, i), Name: "Official Trailer", Language: "en", IsOfficial: true, SizeHint: 1080})
		}
	} else {
		item.SeasonCount = int32(len(t.Seasons)) //nolint:gosec // At most a few dozen.
		item.FirstAirDate, item.LastAirDate = fmt.Sprintf("%d-01-05", t.Year), fmt.Sprintf("%d-12-01", t.Year+len(t.Seasons)-1)
		item.Status, item.AirTime = "Continuing", "21:00"
		item.Networks = []string{"Network " + titlePlaces[r.IntN(len(titlePlaces))]}
	}
	var err error
	if s.slug == providerTMDB {
		score := math.Round(10*(4+5*r.Float64())) / 10
		if item.Ratings, err = structpb.NewStruct(map[string]any{"tmdb": score,
			"sources": map[string]any{"tmdb": map[string]any{"score": score * 10, "votes": float64(10 + r.IntN(20000))}}}); err != nil {
			return nil, err
		}
	}
	if item.Metadata, err = structpb.NewStruct(map[string]any{"keywords": keywords}); err != nil {
		return nil, err
	}
	return &pluginv1.GetMetadataResponse{Item: item}, nil
}

func (s *stubServer) GetSeasons(ctx context.Context, req *pluginv1.GetSeasonsRequest) (*pluginv1.GetSeasonsResponse, error) {
	t := s.find(kindSeries, req.GetSeriesProviderId(), req.GetProviderIds())
	if t == nil {
		return &pluginv1.GetSeasonsResponse{}, s.unknown(ctx, "detail", kindSeries, s.ownID(req.GetSeriesProviderId(), req.GetProviderIds()))
	}
	if err := s.detail(ctx, t); err != nil {
		return nil, err
	}
	if s.slug == providerTVDB && t.Foreign {
		translations, ctx := errgroup.WithContext(ctx)
		translations.SetLimit(5)
		for i := range t.Seasons {
			translations.Go(func() error { return s.upstream(ctx, "season-translation", fmt.Sprintf("%d:%d", t.TVDB, i+1)) })
		}
		if err := translations.Wait(); err != nil {
			return nil, err
		}
	}
	out := new(pluginv1.GetSeasonsResponse)
	for i := range t.Seasons {
		n := i + 1
		id := strconv.Itoa(s.id(t)*100 + n)
		out.Seasons = append(out.Seasons, &pluginv1.SeasonRecord{
			SeasonNumber: int32(n), Title: fmt.Sprint("Season ", n), Overview: s.text(t, "season", 200, n),
			AirDate: fmt.Sprintf("%d-01-05", t.Year+i), PosterPath: s.art("poster", t, n), ProviderId: id, ProviderIds: stringsStruct(map[string]string{s.slug: id}),
		})
	}
	return out, nil
}

func (s *stubServer) GetEpisodes(ctx context.Context, req *pluginv1.GetEpisodesRequest) (*pluginv1.GetEpisodesResponse, error) {
	t := s.find(kindSeries, req.GetSeriesProviderId(), req.GetProviderIds())
	n := int(req.GetSeasonNumber())
	if t == nil {
		return &pluginv1.GetEpisodesResponse{}, s.unknown(ctx, "episodes", kindSeries, s.ownID(req.GetSeriesProviderId(), req.GetProviderIds()))
	}
	if err := s.season(ctx, t, n); err != nil {
		return nil, err
	}
	out := new(pluginv1.GetEpisodesResponse)
	if n < 1 || n > len(t.Seasons) {
		return out, nil
	}
	start := time.Date(t.Year+n-1, time.January, 5, 0, 0, 0, 0, time.UTC)
	for e := 1; e <= t.Seasons[n-1]; e++ {
		id := strconv.Itoa((s.id(t)%10_000_000)*10_000 + n*100 + e)
		out.Episodes = append(out.Episodes, &pluginv1.EpisodeRecord{
			SeasonNumber: int32(n), EpisodeNumber: int32(e), Title: s.text(t, "episode-title", 14, n, e), //nolint:gosec // Small numbers.
			Overview: s.text(t, "episode", 260, n, e), AirDate: start.AddDate(0, 0, 7*(e-1)).Format(time.DateOnly), Runtime: 45,
			StillPath: s.art("still", t, n, e), ProviderId: id, ProviderIds: stringsStruct(map[string]string{s.slug: id}),
		})
	}
	return out, nil
}

func (s *stubServer) GetImages(ctx context.Context, req *pluginv1.GetImagesRequest) (*pluginv1.GetImagesResponse, error) {
	t := s.find(req.GetItemType(), req.GetProviderId(), req.GetProviderIds())
	if t == nil {
		return &pluginv1.GetImagesResponse{}, s.unknown(ctx, "detail", req.GetItemType(), s.ownID(req.GetProviderId(), req.GetProviderIds()))
	}
	if req.SeasonNumber != nil {
		// TVDB finds the season's ID in the series, TMDB asks for the season to
		// tell which poster is its own.
		if s.slug == providerTVDB {
			if err := s.detail(ctx, t); err != nil {
				return nil, err
			}
		}
		if err := s.upstream(ctx, "season-images", fmt.Sprint(s.id(t), ":", req.GetSeasonNumber())); err != nil {
			return nil, err
		}
		if s.slug == providerTMDB {
			if err := s.season(ctx, t, int(req.GetSeasonNumber())); err != nil {
				return nil, err
			}
		}
		return &pluginv1.GetImagesResponse{Images: []*pluginv1.ImageRecord{{Kind: "poster", Url: s.art("poster", t, int(req.GetSeasonNumber())),
			Language: "en", Width: 1000, Height: 1500, SeasonNumber: req.SeasonNumber}}}, nil
	}
	if err := s.detail(ctx, t); err != nil {
		return nil, err
	}
	out := new(pluginv1.GetImagesResponse)
	for _, kind := range []struct {
		role          string
		width, height int32
		count         int
	}{{"poster", 1000, 1500, 2 + int(110*t.Weight)}, {"backdrop", 1920, 1080, 1 + int(130*t.Weight)}, {"logo", 800, 310, 1 + int(20*t.Weight)}} {
		for i := range kind.count {
			language, rating := "en", 5.3-float64(i)/100
			if i%3 == 2 {
				language = ""
			}
			details := &structpb.Struct{Fields: map[string]*structpb.Value{
				"rating": structpb.NewNumberValue(rating), "includes_text": structpb.NewBoolValue(language != "")}}
			out.Images = append(out.Images, &pluginv1.ImageRecord{Kind: kind.role, Url: s.art(kind.role, t, i), Language: language,
				Width: kind.width, Height: kind.height, Metadata: details})
		}
	}
	return out, nil
}

// ResolveImageURL points at an address nothing answers: scans only store
// artwork sources, and downloads aren't part of a pass.
func (s *stubServer) ResolveImageURL(_ context.Context, req *pluginv1.ResolveImageURLRequest) (*pluginv1.ResolveImageURLResponse, error) {
	return &pluginv1.ResolveImageURLResponse{Url: stubImageURL(req.GetPath())}, nil
}

func (s *stubServer) ResolveImageURLs(_ context.Context, req *pluginv1.ResolveImageURLsRequest) (*pluginv1.ResolveImageURLsResponse, error) {
	urls := make(map[string]string, len(req.GetPaths()))
	for _, path := range req.GetPaths() {
		urls[path] = stubImageURL(path)
	}
	return &pluginv1.ResolveImageURLsResponse{Urls: urls}, nil
}

func stubImageURL(path string) string {
	return "https://images.invalid/" + strings.ReplaceAll(path, "://", "/")
}

func (s *stubStats) add(other stubStats) {
	if s.Upstream == nil {
		s.Upstream = make(map[string]int64)
	}
	for kind, n := range other.Upstream {
		s.Upstream[kind] += n
	}
	s.CPUMS += other.CPUMS
}

func (s stubStats) minus(before stubStats) stubStats {
	out := stubStats{Upstream: maps.Clone(s.Upstream), CPUMS: s.CPUMS - before.CPUMS}
	for kind, n := range before.Upstream {
		if out.Upstream[kind] -= n; out.Upstream[kind] == 0 {
			delete(out.Upstream, kind)
		}
	}
	return out
}
