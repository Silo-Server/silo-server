package metadata

import (
	"context"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

// hookPersonProvider answers after running hook, standing in for whatever
// happens while the lookup is out.
type hookPersonProvider struct {
	hook   func()
	detail *PersonDetailResult
}

func (p hookPersonProvider) Slug() string { return "tmdb" }
func (p hookPersonProvider) Name() string { return "tmdb" }
func (p hookPersonProvider) GetPersonDetail(context.Context, PersonDetailRequest) (*PersonDetailResult, error) {
	p.hook()
	return p.detail, nil
}

// An admin's id correction made during the lookup wins: the answer, about the
// old id, is neither stored nor recorded as an outcome.
func TestPersonRefreshKeepsAnIDCorrectionMadeDuringTheLookup(t *testing.T) {
	repo := newFakePersonRefreshRepo(models.Person{ID: 7, Name: "Person", TmdbID: "7"})
	corrected := models.Person{ID: 7, Name: "Person", TmdbID: "70"}
	provider := hookPersonProvider{
		hook:   func() { repo.persons[7] = corrected },
		detail: &PersonDetailResult{Name: "Person", Bio: "About the old id"},
	}
	service := &PersonRefreshService{repo: repo}

	got, err := service.refreshPersonWithProviders(context.Background(), 7, []Provider{provider})
	if err != nil {
		t.Fatal(err)
	}
	if got.TmdbID != "70" || got.Bio != "" {
		t.Fatalf("returned %+v, want the corrected person unchanged", got)
	}
	if repo.persons[7] != corrected {
		t.Fatalf("stored %+v, want the correction kept", repo.persons[7])
	}
	if len(repo.outcomes) != 0 {
		t.Fatalf("recorded outcomes %v, want none", repo.outcomes)
	}
}

// Refreshed photos follow metadata.cache_images as it changes, from either
// value at startup, including a change made while the server is still starting
// or while the lookup is out.
func TestPersonRefreshPhotoCachingFollowsTheSetting(t *testing.T) {
	const photo = "https://images.example/new.jpg"
	for _, tc := range []struct {
		name string
		// startup is the setting's value when the server starts, and
		// unreported a change loaded before the wiring registers its callback.
		// Each refresh then saves before, when set, and during while the
		// lookup is out.
		startup    bool
		unreported *bool
		refreshes  []photoRefresh
	}{
		{name: "turned on, then off", startup: false, refreshes: []photoRefresh{
			{person: 7},
			{person: 7, before: new(true), queued: true},
			{person: 8, before: new(false)},
		}},
		{name: "turned off, then on", startup: true, refreshes: []photoRefresh{
			{person: 7, queued: true},
			{person: 8, before: new(false)},
			{person: 8, before: new(true), queued: true},
		}},
		{name: "changed during the lookup", startup: false, refreshes: []photoRefresh{
			{person: 7, during: new(true), queued: true},
			{person: 8, during: new(false)},
		}},
		{name: "turned on during startup", startup: false, unreported: new(true), refreshes: []photoRefresh{{person: 7, queued: true}}},
		{name: "turned off during startup", startup: true, unreported: new(false), refreshes: []photoRefresh{{person: 7}}},
		{name: "local photo kept", startup: true, refreshes: []photoRefresh{{person: 9}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakePersonRefreshRepo(
				models.Person{ID: 7, Name: "Seven", TmdbID: "700"},
				models.Person{ID: 8, Name: "Eight", TmdbID: "800"},
				models.Person{ID: 9, Name: "Nine", TmdbID: "900", PhotoPath: "local/people/9/profile", PhotoSourcePath: "file:///media/Film/nine.jpg"},
			)
			jobs := &recordingImageCacheJobEnqueuer{}
			people := &PersonRefreshService{repo: repo}
			live := &config.Config{Metadata: config.MetadataConfig{CacheImages: tc.startup}}
			var changed func(old, updated *config.Config)
			save := func(enabled *bool) {
				if enabled == nil {
					return
				}
				old := live
				live = &config.Config{Metadata: config.MetadataConfig{CacheImages: *enabled}}
				if changed != nil {
					changed(old, live)
				}
			}
			onChange := func(fn func(old, updated *config.Config)) {
				save(tc.unreported)
				changed = fn
			}
			WireArtworkCaching(onChange, func() *config.Config { return live },
				&MetadataService{}, people, jobs, NewImageCacheProcessorWithTargets(&fakeImageCacheJobs{}, &fakeImageCacher{}, nil, ImageCacheProcessorTargets{}))

			for i, r := range tc.refreshes {
				jobs.inputs = nil
				save(r.before)
				provider := hookPersonProvider{
					hook:   func() { save(r.during) },
					detail: &PersonDetailResult{PhotoPath: photo},
				}
				if _, err := people.refreshPersonWithProviders(context.Background(), r.person, []Provider{provider}); err != nil {
					t.Fatal(err)
				}
				var want []EnqueueImageCacheJobInput
				if r.queued {
					want = []EnqueueImageCacheJobInput{{
						TargetType:        ImageCacheTargetPerson,
						TargetContentID:   strconv.FormatInt(r.person, 10),
						SourcePath:        photo,
						ProviderID:        "tmdb",
						ProviderContentID: repo.persons[r.person].TmdbID,
						ContentType:       "people",
						ImageType:         ImageCacheImageProfile,
						RequeueSucceeded:  true,
					}}
				}
				if !reflect.DeepEqual(jobs.inputs, want) {
					t.Fatalf("refresh %d queued %+v, want %+v", i+1, jobs.inputs, want)
				}
			}
		})
	}
}

// With caching off nothing replaces a stored copy, so a photo the provider
// changed is served from the provider. A copy of the same photo stays, and so
// does one an admin uploaded, which the switch would delete.
func TestPersonRefreshServesAChangedPhotoWhileCachingIsOff(t *testing.T) {
	const stored, photo, upload = "tmdb/people/700/profile", "https://images.example/new.jpg", "upload://sha256:ab"
	for _, tc := range []struct{ source, wantPath, wantSource string }{
		{"https://images.example/old.jpg", photo, photo},
		{photo, stored, photo},
		{upload, stored, upload},
	} {
		repo := newFakePersonRefreshRepo(models.Person{ID: 7, Name: "Seven", TmdbID: "700", PhotoPath: stored, PhotoSourcePath: tc.source})
		provider := hookPersonProvider{hook: func() {}, detail: &PersonDetailResult{PhotoPath: photo}}
		people := &PersonRefreshService{repo: repo}
		if _, err := people.refreshPersonWithProviders(context.Background(), 7, []Provider{provider}); err != nil {
			t.Fatal(err)
		}
		if got := repo.persons[7]; got.PhotoPath != tc.wantPath || got.PhotoSourcePath != tc.wantSource {
			t.Errorf("stored from %s: serves %q from %q, want %q from %q", tc.source, got.PhotoPath, got.PhotoSourcePath, tc.wantPath, tc.wantSource)
		}
	}
}

type photoRefresh struct {
	person         int64
	before, during *bool
	queued         bool
}

func (s *PersonRefreshService) refreshPersonWithProviders(
	ctx context.Context,
	id int64,
	providers []Provider,
) (*models.Person, error) {
	return s.refreshPerson(ctx, id, func(context.Context) ([]Provider, error) { return providers, nil }, time.Time{})
}
