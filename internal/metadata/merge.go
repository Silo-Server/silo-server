package metadata

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
)

// MergeMetadata merges source into target respecting locked fields and merge mode.
func MergeMetadata(source, target *MetadataResult, locked []MetadataField, mode MergeMode) {
	if source == nil {
		return
	}
	isLocked := func(f MetadataField) bool {
		return slices.Contains(locked, f)
	}

	// Scalar fields
	if !isLocked(FieldName) {
		mergeScalar(&target.Title, source.Title, mode)
		mergeScalar(&target.OriginalTitle, source.OriginalTitle, mode)
		mergeScalar(&target.SortTitle, source.SortTitle, mode)
	}
	if !isLocked(FieldOverview) {
		mergeText(&target.Overview, &target.OverviewLanguage, source.Overview, source.OverviewLanguage, mode)
		mergeText(&target.Tagline, &target.taglineLanguage, source.Tagline, source.taglineLanguage, mode)
	}
	if !isLocked(FieldRuntime) {
		mergeInt(&target.Runtime, source.Runtime, mode)
	}
	if !isLocked(FieldContentRating) {
		mergeScalar(&target.ContentRating, source.ContentRating, mode)
	}
	mergeAdvisory(target, source, mode)
	if !isLocked(FieldRating) {
		mergeFloat(&target.Ratings.IMDB, source.Ratings.IMDB, mode)
		mergeFloat(&target.Ratings.TMDB, source.Ratings.TMDB, mode)
		mergeFloat(&target.Ratings.RTCritic, source.Ratings.RTCritic, mode)
		mergeFloat(&target.Ratings.RTAudience, source.Ratings.RTAudience, mode)
		mergeRatingSources(&target.RatingSources, source.RatingSources, mode)
	}

	// Year and release/air dates lock together under FieldReleaseDates.
	if !isLocked(FieldReleaseDates) {
		mergeInt(&target.Year, source.Year, mode)
		mergeScalar(&target.ReleaseDate, source.ReleaseDate, mode)
		mergeScalar(&target.DigitalReleaseDate, source.DigitalReleaseDate, mode)
		mergeScalar(&target.PhysicalReleaseDate, source.PhysicalReleaseDate, mode)
		mergeScalar(&target.FirstAirDate, source.FirstAirDate, mode)
		mergeScalar(&target.LastAirDate, source.LastAirDate, mode)
	}
	mergeScalar(&target.OriginalLanguage, source.OriginalLanguage, mode)

	// Series fields (not lockable — structural)
	mergeInt(&target.SeasonCount, source.SeasonCount, mode)
	mergeScalar(&target.ShowStatus, source.ShowStatus, mode)
	mergeScalar(&target.EpisodeLabels, source.EpisodeLabels, mode)
	if !isLocked(FieldAirSchedule) {
		mergeScalar(&target.AirTime, source.AirTime, mode)
		mergeScalar(&target.AirTimezone, source.AirTimezone, mode)
	}

	// Genres follow provider priority during FillEmpty instead of unioning tags
	// from later providers, which can create noisy hybrid classifications.
	if !isLocked(FieldGenres) {
		mergePrioritizedStringSlice(&target.Genres, source.Genres, mode)
	}
	// Accumulate other arrays
	if !isLocked(FieldStudios) {
		mergeStringSlice(&target.Studios, source.Studios, mode)
		mergeStringSlice(&target.Networks, source.Networks, mode)
	}
	if !isLocked(FieldTags) {
		mergeStringSlice(&target.Countries, source.Countries, mode)
		mergeStringSlice(&target.Keywords, source.Keywords, mode)
	}

	// Smart merge people (unified cast/crew); each role group has its own lock.
	mergePeopleUnlocked(&target.People, source.People, mode, isLocked(FieldCast), isLocked(FieldCrew))

	// Images: FieldImages locks every slot, each slot lock its own.
	if !isLocked(FieldImages) && !isLocked(FieldPoster) {
		mergeScalar(&target.PosterPath, source.PosterPath, mode)
		mergeScalar(&target.PosterThumbhash, source.PosterThumbhash, mode)
	}
	if !isLocked(FieldImages) && !isLocked(FieldBackdrop) {
		mergeScalar(&target.BackdropPath, source.BackdropPath, mode)
		mergeScalar(&target.BackdropThumbhash, source.BackdropThumbhash, mode)
	}
	if !isLocked(FieldImages) && !isLocked(FieldLogo) {
		mergeScalar(&target.LogoPath, source.LogoPath, mode)
	}

	// Remote videos accumulate across providers (TMDB trailers + another
	// provider's clips can coexist), deduped by provider identity.
	if !isLocked(FieldVideos) {
		mergeVideos(&target.Videos, source.Videos)
	}

	// Provider IDs always accumulate, never overwrite
	mergeProviderIDs(target, source)
	target.WorkClaims = append(target.WorkClaims, source.WorkClaims...)
}

// MergeGlobalMetadata merges only provider-invariant fields, preserving any
// language-specific presentation fields already stored on the target.
func MergeGlobalMetadata(source, target *MetadataResult, locked []MetadataField, mode MergeMode) {
	if source == nil {
		return
	}
	isLocked := func(f MetadataField) bool {
		return slices.Contains(locked, f)
	}

	if !isLocked(FieldRuntime) {
		mergeInt(&target.Runtime, source.Runtime, mode)
	}
	if !isLocked(FieldContentRating) {
		mergeScalar(&target.ContentRating, source.ContentRating, mode)
	}
	mergeAdvisory(target, source, mode)
	if !isLocked(FieldRating) {
		mergeFloat(&target.Ratings.IMDB, source.Ratings.IMDB, mode)
		mergeFloat(&target.Ratings.TMDB, source.Ratings.TMDB, mode)
		mergeFloat(&target.Ratings.RTCritic, source.Ratings.RTCritic, mode)
		mergeFloat(&target.Ratings.RTAudience, source.Ratings.RTAudience, mode)
		mergeRatingSources(&target.RatingSources, source.RatingSources, mode)
	}

	if !isLocked(FieldReleaseDates) {
		mergeInt(&target.Year, source.Year, mode)
		mergeScalar(&target.ReleaseDate, source.ReleaseDate, mode)
		mergeScalar(&target.DigitalReleaseDate, source.DigitalReleaseDate, mode)
		mergeScalar(&target.PhysicalReleaseDate, source.PhysicalReleaseDate, mode)
		mergeScalar(&target.FirstAirDate, source.FirstAirDate, mode)
		mergeScalar(&target.LastAirDate, source.LastAirDate, mode)
	}
	mergeScalar(&target.OriginalTitle, source.OriginalTitle, mode)
	mergeScalar(&target.OriginalLanguage, source.OriginalLanguage, mode)
	mergeInt(&target.SeasonCount, source.SeasonCount, mode)
	mergeScalar(&target.ShowStatus, source.ShowStatus, mode)
	mergeScalar(&target.EpisodeLabels, source.EpisodeLabels, mode)
	if !isLocked(FieldAirSchedule) {
		mergeScalar(&target.AirTime, source.AirTime, mode)
		mergeScalar(&target.AirTimezone, source.AirTimezone, mode)
	}

	if !isLocked(FieldGenres) {
		mergePrioritizedStringSlice(&target.Genres, source.Genres, mode)
	}
	if !isLocked(FieldStudios) {
		mergeStringSlice(&target.Studios, source.Studios, mode)
		mergeStringSlice(&target.Networks, source.Networks, mode)
	}
	if !isLocked(FieldTags) {
		mergeStringSlice(&target.Countries, source.Countries, mode)
		mergeStringSlice(&target.Keywords, source.Keywords, mode)
	}
	mergePeopleUnlocked(&target.People, source.People, mode, isLocked(FieldCast), isLocked(FieldCrew))
	if !isLocked(FieldVideos) {
		mergeVideos(&target.Videos, source.Videos)
	}

	mergeProviderIDs(target, source)
	target.WorkClaims = append(target.WorkClaims, source.WorkClaims...)
}

// mergeVideos accumulates source videos into target, skipping entries the
// target already has from the same provider (same provider video id) or that
// point at the same hosted video (same site/site_key). Unlike scalar fields
// this ignores MergeMode: the set is replaced wholesale at persist time each
// refresh, so within one refresh pass accumulation is always correct.
func mergeVideos(target *[]RemoteVideo, source []RemoteVideo) {
	if len(source) == 0 {
		return
	}
	seen := make(map[string]bool, len(*target)*2)
	for _, v := range *target {
		seen["p|"+v.Provider+"|"+v.ProviderKey] = true
		seen["s|"+strings.ToLower(v.Site)+"|"+v.SiteKey] = true
	}
	for _, v := range source {
		providerKey := "p|" + v.Provider + "|" + v.ProviderKey
		siteKey := "s|" + strings.ToLower(v.Site) + "|" + v.SiteKey
		if seen[providerKey] || (v.SiteKey != "" && seen[siteKey]) {
			continue
		}
		seen[providerKey] = true
		seen[siteKey] = true
		*target = append(*target, v)
	}
}

// MergeSeasonResult merges source into target using the standard metadata
// fallback contract for season-level fields.
func MergeSeasonResult(source, target *SeasonResult, mode MergeMode) {
	if source == nil {
		return
	}

	mergeScalar(&target.ContentID, source.ContentID, mode)
	mergeInt(&target.SeasonNumber, source.SeasonNumber, mode)
	mergeScalar(&target.Title, source.Title, mode)
	mergeText(&target.Overview, &target.OverviewLanguage, source.Overview, source.OverviewLanguage, mode)
	mergeScalar(&target.AirDate, source.AirDate, mode)
	mergeScalar(&target.PosterPath, source.PosterPath, mode)
	mergeScalar(&target.PosterThumbhash, source.PosterThumbhash, mode)
	mergeScalar(&target.BackdropPath, source.BackdropPath, mode)
}

// MergeEpisodeResult merges source into target using the standard metadata
// fallback contract for episode-level fields.
func MergeEpisodeResult(source, target *EpisodeResult, mode MergeMode) {
	if source == nil {
		return
	}

	if len(source.customIDs) > 0 {
		// Keep the first answer per source without mutating a provider's result.
		ids := maps.Clone(source.customIDs)
		maps.Copy(ids, target.customIDs)
		target.customIDs = ids
	}
	mergeScalar(&target.ContentID, source.ContentID, mode)
	mergeInt(&target.SeasonNumber, source.SeasonNumber, mode)
	mergeInt(&target.EpisodeNumber, source.EpisodeNumber, mode)
	mergeScalar(&target.Title, source.Title, mode)
	mergeText(&target.Overview, &target.OverviewLanguage, source.Overview, source.OverviewLanguage, mode)
	mergeScalar(&target.AirDate, source.AirDate, mode)
	mergeInt(&target.Runtime, source.Runtime, mode)
	mergeFloat(&target.Ratings.IMDB, source.Ratings.IMDB, mode)
	mergeFloat(&target.Ratings.TMDB, source.Ratings.TMDB, mode)
	mergeFloat(&target.Ratings.RTCritic, source.Ratings.RTCritic, mode)
	mergeFloat(&target.Ratings.RTAudience, source.Ratings.RTAudience, mode)
	mergeScalar(&target.StillPath, source.StillPath, mode)
	mergeScalar(&target.StillThumbhash, source.StillThumbhash, mode)
	mergeProviderIDMap(&target.ProviderIDs, source.ProviderIDs)
}

// MergePersonDetail merges source into target using the standard metadata
// fallback contract for person-level fields.
func MergePersonDetail(source, target *PersonDetailResult, mode MergeMode) {
	if source == nil {
		return
	}

	mergeScalar(&target.Name, source.Name, mode)
	mergeScalar(&target.SortName, source.SortName, mode)
	mergeScalar(&target.Bio, source.Bio, mode)
	mergeScalar(&target.BirthDate, source.BirthDate, mode)
	mergeScalar(&target.DeathDate, source.DeathDate, mode)
	mergeScalar(&target.Birthplace, source.Birthplace, mode)
	mergeScalar(&target.Homepage, source.Homepage, mode)
	mergeScalar(&target.PhotoPath, source.PhotoPath, mode)
	mergeScalar(&target.PhotoSourcePath, source.PhotoSourcePath, mode)
	mergeScalar(&target.PhotoThumbhash, source.PhotoThumbhash, mode)
	mergeProviderIDMap(&target.ProviderIDs, source.ProviderIDs)
}

// mergeProviderIDs adds new IDs without overwriting existing ones.
func mergeProviderIDs(target, source *MetadataResult) {
	if len(source.ProviderIDs) == 0 {
		return
	}
	if target.ProviderIDs == nil {
		target.ProviderIDs = make(map[string]string)
	}
	for k, v := range source.ProviderIDs {
		if v == "" {
			continue
		}
		if _, exists := target.ProviderIDs[k]; !exists {
			target.ProviderIDs[k] = v
		}
	}
}

func mergeProviderIDMap(target *map[string]string, source map[string]string) {
	if len(source) == 0 {
		return
	}
	if *target == nil {
		*target = make(map[string]string)
	}
	for key, value := range source {
		if value == "" {
			continue
		}
		if (*target)[key] == "" {
			(*target)[key] = value
		}
	}
}

// mergeRatingSources merges per-source ratings one source at a time, with the
// scalar rating rules: fill-empty keeps a source the target already has, and
// replace-unlocked takes the incoming score for every source the source
// reports. Neither mode removes a source the incoming result lacks.
func mergeRatingSources(target *map[string]RatingSource, source map[string]RatingSource, mode MergeMode) {
	if len(source) == 0 {
		return
	}
	if *target == nil {
		*target = make(map[string]RatingSource, len(source))
	}
	for name, rating := range source {
		if _, exists := (*target)[name]; exists && mode != MergeReplaceUnlocked {
			continue
		}
		(*target)[name] = rating
	}
}

// mergeAdvisory merges the advisory age and its source as one unit.
//
// Merging them as separate scalars would let a new age land beside the
// previous provider's source and misattribute the recommendation. They move
// together or not at all.
//
// The advisory is deliberately not gated on FieldContentRating: that lock
// protects a manual certification correction, and the advisory is a different
// number from a different body that no one can edit by hand. It has no lock of
// its own for the same reason.
func mergeAdvisory(target, source *MetadataResult, mode MergeMode) {
	if source.AdvisoryAge <= 0 || source.AdvisorySource == "" {
		return
	}
	if mode == MergeReplaceUnlocked || target.AdvisoryAge <= 0 {
		target.AdvisoryAge = source.AdvisoryAge
		target.AdvisorySource = source.AdvisorySource
	}
}

// clearPreviousMatch empties the stored fields a metadata provider supplies,
// before a correction of the item's match merges the new match's values. The
// stored values describe a different title, so one the new match lacks must not
// stay behind, even when a provider failed to answer. Locked fields keep the
// admin's value. A refresh never does this: it can't tell a value the provider
// lacks from one it failed to send.
//
// The title stays, since an item always has one, and artwork stays, since local
// artwork and cached copies have their own rules in the artwork pass.
func clearPreviousMatch(stored *MetadataResult, locked []MetadataField) {
	if !isFieldLocked(locked, FieldName) {
		stored.SortTitle, stored.OriginalTitle = "", ""
	}
	if !isFieldLocked(locked, FieldOverview) {
		stored.Overview, stored.Tagline = "", ""
	}
	if !isFieldLocked(locked, FieldRuntime) {
		stored.Runtime = 0
	}
	if !isFieldLocked(locked, FieldContentRating) {
		stored.ContentRating = ""
	}
	stored.AdvisoryAge, stored.AdvisorySource = 0, ""
	if !isFieldLocked(locked, FieldRating) {
		stored.Ratings = Ratings{}
	}
	if !isFieldLocked(locked, FieldReleaseDates) {
		stored.Year = 0
		stored.ReleaseDate, stored.DigitalReleaseDate, stored.PhysicalReleaseDate = "", "", ""
		stored.FirstAirDate, stored.LastAirDate = "", ""
	}
	stored.OriginalLanguage, stored.ShowStatus, stored.SeasonCount = "", "", 0
	stored.EpisodeLabels = ""
	if !isFieldLocked(locked, FieldAirSchedule) {
		stored.AirTime, stored.AirTimezone = "", ""
	}
	if !isFieldLocked(locked, FieldGenres) {
		stored.Genres = []string{}
	}
	if !isFieldLocked(locked, FieldStudios) {
		stored.Studios, stored.Networks = []string{}, []string{}
	}
	if !isFieldLocked(locked, FieldTags) {
		stored.Countries, stored.Keywords = []string{}, []string{}
	}
	cast, crew := splitPeopleByRole(stored.People)
	stored.People = nil
	if isFieldLocked(locked, FieldCast) {
		stored.People = append(stored.People, cast...)
	}
	if isFieldLocked(locked, FieldCrew) {
		stored.People = append(stored.People, crew...)
	}
}

// refreshHomeReleaseDates gives a stored item the provider chain's current
// home release dates, whatever the refresh's merge mode. Providers announce
// them late and revise them, they alone place a movie on the calendar, and only
// a provider supplies them, so a stored date is never a manual correction a
// fill-empty refresh must keep. The FieldReleaseDates lock still holds them. A
// date the provider stops sending stays.
func refreshHomeReleaseDates(stored, fresh *MetadataResult, locked []MetadataField) {
	if isFieldLocked(locked, FieldReleaseDates) {
		return
	}
	mergeScalar(&stored.DigitalReleaseDate, fresh.DigitalReleaseDate, MergeReplaceUnlocked)
	mergeScalar(&stored.PhysicalReleaseDate, fresh.PhysicalReleaseDate, MergeReplaceUnlocked)
}

func mergeScalar(target *string, source string, mode MergeMode) {
	if source == "" {
		return
	}
	if mode == MergeReplaceUnlocked || *target == "" {
		*target = source
	}
}

// mergeText is mergeScalar for text whose language goes with it.
func mergeText(target, targetLanguage *string, source, sourceLanguage string, mode MergeMode) {
	if source != "" && (mode == MergeReplaceUnlocked || *target == "") {
		*target, *targetLanguage = source, sourceLanguage
	}
}

func mergeInt(target *int, source int, mode MergeMode) {
	if source == 0 {
		return
	}
	if mode == MergeReplaceUnlocked || *target == 0 {
		*target = source
	}
}

func mergeFloat(target *float64, source float64, mode MergeMode) {
	if source == 0 {
		return
	}
	if mode == MergeReplaceUnlocked || *target == 0 {
		*target = source
	}
}

func mergeStringSlice(target *[]string, source []string, mode MergeMode) {
	if len(source) == 0 {
		return
	}
	if mode == MergeReplaceUnlocked {
		*target = source
		return
	}
	// FillEmpty: accumulate unique
	if len(*target) == 0 {
		*target = source
		return
	}
	seen := make(map[string]bool, len(*target))
	for _, s := range *target {
		seen[strings.ToLower(s)] = true
	}
	for _, s := range source {
		if !seen[strings.ToLower(s)] {
			*target = append(*target, s)
			seen[strings.ToLower(s)] = true
		}
	}
}

func mergePrioritizedStringSlice(target *[]string, source []string, mode MergeMode) {
	if len(source) == 0 {
		return
	}
	if mode == MergeReplaceUnlocked || len(*target) == 0 {
		*target = source
	}
}

// isCastKind reports whether a credit belongs to the cast (FieldCast) rather
// than the crew (FieldCrew).
func isCastKind(kind models.PersonKind) bool {
	return kind == models.PersonKindActor || kind == models.PersonKindGuestStar
}

// splitPeopleByRole splits credits into cast and crew, keeping their order.
func splitPeopleByRole(people []models.ItemPerson) (cast, crew []models.ItemPerson) {
	for _, p := range people {
		if isCastKind(p.Kind) {
			cast = append(cast, p)
		} else {
			crew = append(crew, p)
		}
	}
	return cast, crew
}

// mergePeopleUnlocked merges source credits into target, leaving the target's
// cast alone under a Cast lock and its crew alone under a Crew lock. With one
// group locked, the other merges on its own and the result lists cast before
// crew.
func mergePeopleUnlocked(target *[]models.ItemPerson, source []models.ItemPerson, mode MergeMode, castLocked, crewLocked bool) {
	switch {
	case castLocked && crewLocked:
		return
	case !castLocked && !crewLocked:
		mergePeople(target, source, mode)
		return
	}
	targetCast, targetCrew := splitPeopleByRole(*target)
	sourceCast, sourceCrew := splitPeopleByRole(source)
	if castLocked {
		mergePeople(&targetCrew, sourceCrew, mode)
	} else {
		mergePeople(&targetCast, sourceCast, mode)
	}
	*target = append(targetCast, targetCrew...)
}

func mergePeople(target *[]models.ItemPerson, source []models.ItemPerson, mode MergeMode) {
	if len(source) == 0 {
		return
	}
	if mode == MergeReplaceUnlocked {
		*target = source
		return
	}
	if len(*target) == 0 {
		*target = source
		return
	}
	*target = append(*target, enrichPeople(*target, source)...)
}

// enrichPeople fills IDs, photos and roles on the target's credits from the
// source credits of the same person in the same role group, and returns the
// source credits that match nobody. It never extends target. Matching stays
// within a role group, so a director credit is not folded into the same
// person's actor credit; an actor one provider lists as a guest star is still
// one cast credit.
func enrichPeople(target, source []models.ItemPerson) (unmatched []models.ItemPerson) {
	targets, sources := indexPersonCredits(target), indexPersonCredits(source)
	for _, sp := range source {
		people := targets.match(sp, sources)
		if len(people) == 0 {
			unmatched = append(unmatched, sp)
			continue
		}
		var slots []int
		for _, person := range people {
			slots = append(slots, person.slots...)
			// Another credit of this source person now matches by ID.
			fillPersonIDs(&person.person, sp.Person)
			targets.addIDs(person, creditGroup(sp.Kind))
		}
		// A character belongs to one credit: the one that names it, else the
		// first that names none.
		named := slices.ContainsFunc(slots, func(slot int) bool { return target[slot].Character == sp.Character })
		for _, slot := range slots {
			credit := sp
			if named {
				credit.Character = ""
			}
			mergePersonFields(&target[slot], credit)
			named = named || target[slot].Character == sp.Character
		}
	}
	return unmatched
}

// creditedPerson is one distinct person among a list's credits in a role
// group. Providers emit a credit per job or character, so one person can hold
// several.
type creditedPerson struct {
	person models.Person // name, and the IDs their credits carry
	slots  []int         // their credits
}

// personCreditIndex finds the distinct people of a credit list by name and by
// external ID, each within a role group.
type personCreditIndex struct {
	byName map[string][]*creditedPerson
	byID   map[string][]*creditedPerson
}

func indexPersonCredits(credits []models.ItemPerson) *personCreditIndex {
	idx := &personCreditIndex{byName: map[string][]*creditedPerson{}, byID: map[string][]*creditedPerson{}}
	var people []*creditedPerson
	for slot, credit := range credits {
		if person := idx.addCredit(slot, credit); person != nil {
			people = append(people, person)
		}
	}
	// IDs are indexed last, once credits that bridge two people have joined them.
	for _, person := range people {
		if len(person.slots) > 0 {
			idx.addIDs(person, creditGroup(credits[person.slots[0]].Kind))
		}
	}
	return idx
}

// addCredit files a credit under the person of its name it resolves to
// (catalog.CanResolvePersonByName), and returns the new person when there is
// none. A credit that resolves to two of them joins the two unless their IDs
// conflict.
func (idx *personCreditIndex) addCredit(slot int, credit models.ItemPerson) *creditedPerson {
	key := personNameKey(credit)
	var found *creditedPerson
	var kept []*creditedPerson
	for _, person := range idx.byName[key] {
		if catalog.CanResolvePersonByName(credit.Person, person.person) {
			if found == nil {
				found = person
				found.slots = append(found.slots, slot)
				fillPersonIDs(&found.person, credit.Person)
			} else if !catalog.ExternalIDsConflict(found.person, person.person) {
				found.slots = append(found.slots, person.slots...)
				fillPersonIDs(&found.person, person.person)
				person.slots = nil
				continue
			}
		}
		kept = append(kept, person)
	}
	if found != nil {
		idx.byName[key] = kept
		return nil
	}
	person := &creditedPerson{person: credit.Person, slots: []int{slot}}
	// An unnamed credit is reachable by ID only.
	if key != "" {
		idx.byName[key] = append(kept, person)
	}
	return person
}

func (idx *personCreditIndex) addIDs(person *creditedPerson, group models.PersonKind) {
	for _, key := range personIDKeys(person.person, group) {
		if !slices.Contains(idx.byID[key], person) {
			idx.byID[key] = append(idx.byID[key], person)
		}
	}
}

// match returns the indexed person sp credits: the one sharing an ID with it,
// once per spelling of their name, else the only one of its name, provided sp's
// own list also has only one and their IDs do not conflict. A sole namesake on
// each side of one title is taken to be one person, even when each provider
// gives only its own ID.
func (idx *personCreditIndex) match(sp models.ItemPerson, source *personCreditIndex) []*creditedPerson {
	for _, key := range personIDKeys(sp.Person, creditGroup(sp.Kind)) {
		var people []*creditedPerson
		for _, person := range idx.byID[key] {
			conflicts := func(other *creditedPerson) bool {
				return catalog.ExternalIDsConflict(person.person, other.person)
			}
			if !catalog.ExternalIDsConflict(person.person, sp.Person) && !slices.ContainsFunc(people, conflicts) {
				people = append(people, person)
			}
		}
		if len(people) > 0 {
			return people
		}
	}
	key := personNameKey(sp)
	targets, sources := idx.byName[key], source.byName[key]
	if len(targets) != 1 || len(sources) != 1 || catalog.ExternalIDsConflict(targets[0].person, sources[0].person) {
		return nil
	}
	return targets
}

// personNameKey keys a credit by name and role group, or "" without a name.
func personNameKey(p models.ItemPerson) string {
	return creditKey(strings.ToLower(strings.TrimSpace(p.Name)), creditGroup(p.Kind))
}

// personIDKeys keys a person's external IDs within a role group, in the order a
// match tries them.
func personIDKeys(p models.Person, group models.PersonKind) []string {
	var keys []string
	for _, id := range [...]struct{ provider, value string }{
		{contentid.ProviderTMDB, p.TmdbID}, {contentid.ProviderIMDB, p.ImdbID},
		{contentid.ProviderTVDB, p.TvdbID}, {"plex", p.PlexGUID},
	} {
		if id.value != "" {
			keys = append(keys, creditKey(id.provider+":"+id.value, group))
		}
	}
	return keys
}

func fillPersonIDs(dst *models.Person, src models.Person) {
	dst.TmdbID = cmp.Or(dst.TmdbID, src.TmdbID)
	dst.ImdbID = cmp.Or(dst.ImdbID, src.ImdbID)
	dst.TvdbID = cmp.Or(dst.TvdbID, src.TvdbID)
	dst.PlexGUID = cmp.Or(dst.PlexGUID, src.PlexGUID)
}

// creditGroup is the role group a credit match stays within: the cast
// (actors and guest stars) as one, each crew kind on its own.
func creditGroup(kind models.PersonKind) models.PersonKind {
	if kind == models.PersonKindGuestStar {
		return models.PersonKindActor
	}
	return kind
}

// creditKey keys a credit by a person identifier and its kind, or "" when the
// identifier is empty.
func creditKey(identifier string, kind models.PersonKind) string {
	if identifier == "" {
		return ""
	}
	return identifier + "|" + strconv.Itoa(int(kind))
}

func mergePersonFields(dst *models.ItemPerson, src models.ItemPerson) {
	if dst.TmdbID == "" {
		dst.TmdbID = src.TmdbID
	}
	if dst.ImdbID == "" {
		dst.ImdbID = src.ImdbID
	}
	if dst.TvdbID == "" {
		dst.TvdbID = src.TvdbID
	}
	if dst.PlexGUID == "" {
		dst.PlexGUID = src.PlexGUID
	}
	if dst.PhotoPath == "" {
		dst.PhotoPath = src.PhotoPath
	}
	if dst.PhotoSourcePath == "" {
		dst.PhotoSourcePath = src.PhotoSourcePath
	}
	if dst.PhotoThumbhash == "" {
		dst.PhotoThumbhash = src.PhotoThumbhash
	}
	if dst.LocalPhotoSource == "" {
		dst.LocalPhotoSource = src.LocalPhotoSource
	}
	if dst.Character == "" {
		dst.Character = src.Character
	}
}
