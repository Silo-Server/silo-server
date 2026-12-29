package storagetransition

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

type memorySettings struct {
	mu     sync.Mutex
	values map[string]string
}

func (s *memorySettings) Get(_ context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.values[key], nil
}
func (s *memorySettings) GetAll(context.Context) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return clone(s.values), nil
}
func (s *memorySettings) Set(_ context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[key] = value
	return nil
}
func (s *memorySettings) SetIfAbsent(_ context.Context, key, value string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values[key] != "" {
		return false, nil
	}
	s.values[key] = value
	return true, nil
}
func (s *memorySettings) UpdateAtomic(_ context.Context, update func(map[string]string) (map[string]string, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	writes, err := update(clone(s.values))
	if err != nil {
		return err
	}
	for key, value := range writes {
		s.values[key] = value
	}
	return nil
}

type memoryStore struct {
	// mu guards objects and the counters: a page's objects copy concurrently.
	mu       sync.Mutex
	identity string
	objects  map[string][]byte
	lists    int
	gets     int
	stats    int
	puts     int
	streams  int
	failGet  bool
}

type memoryJobs struct{}

func (memoryJobs) GetActiveByType(context.Context, string) (*models.AdminJob, error) {
	return nil, adminjob.ErrJobNotFound
}

type activeMemoryJobs struct {
	job         *models.AdminJob
	createCalls int
}

func (j *activeMemoryJobs) GetActiveByType(context.Context, string) (*models.AdminJob, error) {
	return j.job, nil
}

func (j *activeMemoryJobs) Create(context.Context, adminjob.CreateJobInput) (*models.AdminJob, error) {
	j.createCalls++
	return nil, errors.New("unexpected create")
}

type applyingFlakyReadSettings struct {
	*memorySettings
	remainingFailures int
	committed         bool
}

type permanentGetErrorSettings struct {
	*memorySettings
	err error
}

func (s *permanentGetErrorSettings) Get(context.Context, string) (string, error) {
	return "", s.err
}

func (s *applyingFlakyReadSettings) Get(ctx context.Context, key string) (string, error) {
	if s.committed && s.remainingFailures > 0 {
		s.remainingFailures--
		return "", errors.New("injected verification outage")
	}
	return s.memorySettings.Get(ctx, key)
}

func (s *applyingFlakyReadSettings) UpdateAtomic(ctx context.Context, update func(map[string]string) (map[string]string, error)) error {
	err := s.memorySettings.UpdateAtomic(ctx, update)
	if err != nil {
		return err
	}
	s.mu.Lock()
	committed := s.values[blobstore.IdentitySettingKey] != ""
	s.mu.Unlock()
	if committed && !s.committed {
		s.committed = true
		return errors.New("injected ambiguous commit error")
	}
	return nil
}

type rejectingCommitSettings struct{ *memorySettings }

func (s *rejectingCommitSettings) UpdateAtomic(_ context.Context, update func(map[string]string) (map[string]string, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	writes, err := update(clone(s.values))
	if err != nil {
		return err
	}
	if writes[blobstore.IdentitySettingKey] != "" {
		return errors.New("injected commit failure")
	}
	for key, value := range writes {
		s.values[key] = value
	}
	return nil
}

type fencedMemoryStore struct {
	*memoryStore
	onFence  func()
	fenced   bool
	released bool
}

func (s *fencedMemoryStore) BeginMutationFence(context.Context) (func(), error) {
	if s.onFence != nil {
		s.onFence()
	}
	s.fenced = true
	return func() {
		s.fenced = false
		s.released = true
	}, nil
}

type aliasStore struct {
	*memoryStore
	backing map[string][]byte
	prefix  string
	statErr error
}

type failingTargetStore struct {
	*memoryStore
	putErr      error
	getErr      error
	shortDelete bool
}

func (s *failingTargetStore) Put(ctx context.Context, key string, data []byte) error {
	if s.putErr != nil {
		return s.putErr
	}
	return s.memoryStore.Put(ctx, key, data)
}

func (s *failingTargetStore) Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	if s.getErr != nil {
		return nil, blobstore.ObjectInfo{}, s.getErr
	}
	return s.memoryStore.Get(ctx, key)
}

func (s *failingTargetStore) Delete(ctx context.Context, keys []string) (int, error) {
	deleted, err := s.memoryStore.Delete(ctx, keys)
	if s.shortDelete {
		return 0, err
	}
	return deleted, err
}

func (s *aliasStore) physical(key string) string {
	if s.prefix == "" {
		return key
	}
	return strings.Trim(s.prefix, "/") + "/" + key
}

func (s *aliasStore) Put(_ context.Context, key string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.backing[s.physical(key)] = append([]byte(nil), data...)
	return nil
}

func (s *aliasStore) Stat(_ context.Context, key string) (blobstore.ObjectInfo, error) {
	if s.statErr != nil {
		return blobstore.ObjectInfo{}, s.statErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.backing[s.physical(key)]
	if !ok {
		return blobstore.ObjectInfo{}, blobstore.ErrNotFound
	}
	return blobstore.ObjectInfo{Key: key, Size: int64(len(data))}, nil
}

func (s *aliasStore) Delete(_ context.Context, keys []string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	deleted := 0
	for _, key := range keys {
		physical := s.physical(key)
		if _, ok := s.backing[physical]; ok {
			delete(s.backing, physical)
			deleted++
		}
	}
	return deleted, nil
}

func (memoryJobs) Create(_ context.Context, input adminjob.CreateJobInput) (*models.AdminJob, error) {
	return &models.AdminJob{ID: "job", JobType: input.JobType}, nil
}

func (s *memoryStore) Put(_ context.Context, key string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.puts++
	s.objects[key] = append([]byte(nil), data...)
	return nil
}
func (s *memoryStore) PutStream(ctx context.Context, key string, r io.Reader, _ string) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.streams++
	s.mu.Unlock()
	return s.Put(ctx, key, data)
}
func (s *memoryStore) Get(_ context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets++
	if s.failGet {
		return nil, blobstore.ObjectInfo{}, errors.New("injected read failure")
	}
	data, ok := s.objects[key]
	if !ok {
		return nil, blobstore.ObjectInfo{}, blobstore.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(data)), memoryObjectInfo(key, data), nil
}
func (s *memoryStore) Stat(_ context.Context, key string) (blobstore.ObjectInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stats++
	data, ok := s.objects[key]
	if !ok {
		return blobstore.ObjectInfo{}, blobstore.ErrNotFound
	}
	return memoryObjectInfo(key, data), nil
}
func (s *memoryStore) Delete(_ context.Context, keys []string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, key := range keys {
		delete(s.objects, key)
	}
	return len(keys), nil
}
func (s *memoryStore) DeletePrefix(context.Context, string) (int, error) { return 0, nil }
func (s *memoryStore) List(_ context.Context, prefix, cursor string, limit int) ([]blobstore.ObjectInfo, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lists++
	var keys []string
	for key := range s.objects {
		if (prefix == "" || strings.HasPrefix(key, prefix+"/")) && key > cursor {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	if limit > 0 && len(keys) > limit {
		keys = keys[:limit]
	}
	out := make([]blobstore.ObjectInfo, len(keys))
	for i, key := range keys {
		out[i] = memoryObjectInfo(key, s.objects[key])
	}
	next := ""
	if len(keys) > 0 {
		last := keys[len(keys)-1]
		for key := range s.objects {
			if key > last && (prefix == "" || strings.HasPrefix(key, prefix+"/")) {
				next = last
				break
			}
		}
	}
	return out, next, nil
}
func (s *memoryStore) Probe(context.Context) error { return nil }
func (s *memoryStore) Identity() string            { return s.identity }

func memoryObjectInfo(key string, data []byte) blobstore.ObjectInfo {
	digest := sha256.Sum256(data)
	return blobstore.ObjectInfo{Key: key, Size: int64(len(data)), ModTime: time.Unix(1, 0), ETag: fmt.Sprintf("%x", digest)}
}

// stagedSettings returns settings that hold stage as the staged transition.
func stagedSettings(t *testing.T, stage stagedTarget) *memorySettings {
	t.Helper()
	raw, err := json.Marshal(stage)
	if err != nil {
		t.Fatal(err)
	}
	return &memorySettings{values: map[string]string{StagedTargetSettingKey: string(raw)}}
}

func stagedLocal(t *testing.T, dir string) *memorySettings {
	t.Helper()
	return stagedSettings(t, stagedTarget{Values: map[string]string{"artwork.storage_backend": "local", "artwork.local_path": dir}})
}

// sequential copies one object at a time and reports every object, for tests
// that act on a specific progress count or depend on copy order.
func sequential(service *Service) *Service {
	service.copyWorkers = 1
	service.progressInterval = 0
	return service
}

func testService(settings *memorySettings, source *memoryStore) *Service {
	service := New(nil, settings, nil, source, nil)
	service.reconcile = func(context.Context, blobstore.Store, func(float64, string)) (metadata.ArtworkReconcileStats, error) {
		return metadata.ArtworkReconcileStats{Mode: metadata.ArtworkReconcileModeBulkReset, Requeued: 3}, nil
	}
	return service
}

func TestPostRestartReconcileResumesAndClearsRecoveryOnlyAfterCompletion(t *testing.T) {
	target := &memoryStore{identity: "local|target", objects: map[string][]byte{}}
	stage := stagedTarget{ID: "resume-reconcile", Policy: PolicyFresh, SourceIdentity: "s3|old|public|", TargetIdentity: target.Identity(), PublicReconcile: true, Phase: transitionPhaseRestartPending, Values: map[string]string{settingArtworkBackend: blobstore.BackendLocal}}
	settings := stagedSettings(t, stage)
	service := New(nil, settings, nil, target, nil)
	service.progressInterval = 0
	retryObserved := false
	service.postRestartBackoff = func(context.Context, int) error {
		retryObserved = true
		health, healthErr := service.SourceHealth(t.Context(), false)
		if healthErr != nil {
			t.Fatal(healthErr)
		}
		if !health.RecoveryPending || health.RecoveryState != recoveryStateWaitingRetry || !strings.Contains(health.RecoveryError, "injected transient") || health.RecoveryProgress != 25 {
			t.Fatalf("retry health = %#v", health)
		}
		return nil
	}
	calls := 0
	service.reconcileResumable = func(_ context.Context, _ blobstore.Store, checkpoint *metadata.ArtworkReconcileCheckpoint, save func(metadata.ArtworkReconcileCheckpoint) error, report func(float64, string)) (metadata.ArtworkReconcileStats, error) {
		calls++
		if calls == 1 {
			if checkpoint != nil {
				t.Fatal("first reconcile unexpectedly resumed a checkpoint")
			}
			if err := save(metadata.ArtworkReconcileCheckpoint{Done: 25}); err != nil {
				return metadata.ArtworkReconcileStats{}, err
			}
			report(25, "Verified first page")
			return metadata.ArtworkReconcileStats{}, errors.New("injected transient reconcile error")
		}
		if checkpoint == nil || checkpoint.Done != 25 {
			t.Fatalf("resume checkpoint = %#v, want Done=25", checkpoint)
		}
		return metadata.ArtworkReconcileStats{Verified: 10}, nil
	}
	if err := service.FinalizeCommitted(t.Context()); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatal("FinalizeCommitted invoked the reconciler")
	}
	if err := service.RunPostRestartWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !retryObserved || calls != 2 {
		t.Fatalf("retry observed=%t calls=%d, want true and 2", retryObserved, calls)
	}
	if settings.values[StagedTargetSettingKey] != "" || settings.values[config.ArtworkStorageReconcileCheckpointKey] != "" {
		t.Fatalf("completed reconcile retained recovery state: %#v", settings.values)
	}
}

func TestBadCommittedStageDoesNotPreventBootAndBlocksNewTransitions(t *testing.T) {
	for _, tt := range []struct {
		name          string
		unreadable    bool
		recoveryError string
		wantErr       error
	}{
		{name: "unreadable", unreadable: true, recoveryError: "read or decrypted", wantErr: errCommittedStageUnreadable},
		{name: "invalid", recoveryError: "invalid", wantErr: errCommittedStageInvalid},
	} {
		t.Run(tt.name, func(t *testing.T) {
			target := &memoryStore{identity: "local|target", objects: map[string][]byte{}}
			base := &memorySettings{values: map[string]string{StagedTargetSettingKey: "{not-json"}}
			var settings Settings = base
			if tt.unreadable {
				base = stagedSettings(t, stagedTarget{ID: "unreadable", TargetIdentity: target.Identity(), PublicReconcile: true, Phase: transitionPhaseRestartPending})
				settings = &permanentGetErrorSettings{memorySettings: base, err: errors.New("injected decrypt failure")}
			}
			want := base.values[StagedTargetSettingKey]
			service := New(nil, settings, memoryJobs{}, target, nil)

			if err := service.FinalizeCommitted(t.Context()); err != nil {
				t.Fatalf("FinalizeCommitted returned a fatal error: %v", err)
			}
			health, err := service.SourceHealth(t.Context(), false)
			if err != nil {
				t.Fatal(err)
			}
			if !health.RecoveryPending || health.RecoveryState != recoveryStateBlocked || !strings.Contains(health.RecoveryError, tt.recoveryError) {
				t.Fatalf("blocked health = %#v", health)
			}
			_, _, err = service.Start(t.Context(), 1, StartRequest{Policy: PolicyFresh})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Start error = %v, want %v", err, tt.wantErr)
			}
			if base.values[StagedTargetSettingKey] != want {
				t.Fatalf("%s staged setting was rewritten", tt.name)
			}
		})
	}
}

func TestMigrateAllNeverCopiesLegacyAvatarsToPublicOnlyS3(t *testing.T) {
	source := &memoryStore{identity: "s3|old|public|", objects: map[string][]byte{
		"tmdb/poster.webp":              []byte("poster"),
		"profile-avatars/u/avatar.webp": []byte("legacy-private-avatar"),
	}}
	target := &memoryStore{identity: "s3|new|public|", objects: map[string][]byte{}}
	stage := stagedTarget{
		ID:             "public-only",
		Policy:         PolicyMigrateAll,
		SourceIdentity: source.Identity(),
		Phase:          transitionPhaseStaged,
		Values:         map[string]string{"artwork.storage_backend": blobstore.BackendS3, "s3.public_bucket": "public"},
	}
	settings := stagedSettings(t, stage)
	service := New(nil, settings, nil, source, nil)
	service.openPublic = func(map[string]string) (blobstore.Store, error) { return target, nil }
	service.openPrivate = func(map[string]string) blobstore.Store { return nil }
	service.reconcile = func(context.Context, blobstore.Store, func(float64, string)) (metadata.ArtworkReconcileStats, error) {
		return metadata.ArtworkReconcileStats{}, nil
	}

	if _, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{TransitionID: stage.ID, Policy: PolicyMigrateAll}, func(adminjob.StorageTransitionProgress) {}); err != nil {
		t.Fatal(err)
	}
	if _, ok := target.objects["profile-avatars/u/avatar.webp"]; ok {
		t.Fatal("legacy private avatar was copied to public-only S3")
	}
	if string(target.objects["tmdb/poster.webp"]) != "poster" {
		t.Fatal("public artwork was not migrated")
	}
}

func TestCopyMigrationRejectsOverlappingS3Namespaces(t *testing.T) {
	tests := []struct {
		name   string
		source string
		target string
	}{
		{name: "target nested under source", source: "s3|https://s3.example.test|bucket|", target: "s3|https://s3.example.test|bucket|nested"},
		{name: "source nested under target", source: "s3|https://s3.example.test|bucket|nested", target: "s3|https://s3.example.test|bucket|"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := &memoryStore{identity: tt.source, objects: map[string][]byte{"tmdb/a.webp": []byte("poster")}}
			target := &memoryStore{identity: tt.target, objects: map[string][]byte{}}
			stage := stagedTarget{ID: "overlap", Policy: PolicyMigrateAll, SourceIdentity: source.Identity(), Phase: transitionPhaseStaged, Values: map[string]string{"artwork.storage_backend": blobstore.BackendS3, "s3.public_bucket": "bucket"}}
			settings := stagedSettings(t, stage)
			service := New(nil, settings, nil, source, nil)
			service.openPublic = func(map[string]string) (blobstore.Store, error) { return target, nil }
			service.openPrivate = func(map[string]string) blobstore.Store { return nil }

			_, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{TransitionID: stage.ID, Policy: PolicyMigrateAll}, func(adminjob.StorageTransitionProgress) {})
			if err == nil || !strings.Contains(err.Error(), "overlap") {
				t.Fatalf("ExecuteStorageTransition() error = %v, want overlap rejection", err)
			}
			if source.lists != 0 || len(target.objects) != 0 {
				t.Fatalf("overlapping migration touched storage: lists=%d target=%#v", source.lists, target.objects)
			}
		})
	}
}

func TestFreshTransitionValidatesChangedTargetOperations(t *testing.T) {
	for _, scope := range []string{"assets", "private"} {
		for _, failure := range []string{"write", "read", "delete"} {
			t.Run(scope+"/"+failure, func(t *testing.T) {
				source := &memoryStore{identity: "local|source", objects: map[string][]byte{}}
				target := &failingTargetStore{memoryStore: &memoryStore{identity: "s3|target|bucket|", objects: map[string][]byte{}}}
				switch failure {
				case "write":
					target.putErr = errors.New("put denied")
				case "read":
					target.getErr = errors.New("get denied")
				case "delete":
					target.shortDelete = true
				}
				stage := stagedTarget{ID: "target-operations", Policy: PolicyFresh, SourceIdentity: source.Identity(), Phase: transitionPhaseStaged, Values: map[string]string{settingArtworkBackend: blobstore.BackendLocal}}
				settings := stagedSettings(t, stage)
				service := New(nil, settings, nil, source, nil)
				service.openPublic = func(map[string]string) (blobstore.Store, error) {
					if scope == "assets" {
						return target, nil
					}
					return source, nil
				}
				service.openPrivate = func(map[string]string) blobstore.Store {
					if scope == "private" {
						return target
					}
					return nil
				}
				_, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{TransitionID: stage.ID, Policy: PolicyFresh}, func(adminjob.StorageTransitionProgress) {})
				if err == nil || !strings.Contains(err.Error(), failure+" target probe") {
					t.Fatalf("fresh transition with %s denied = %v", failure, err)
				}
				if settings.values[blobstore.IdentitySettingKey] != "" || source.gets != 0 || source.lists != 0 || len(target.objects) != 0 {
					t.Fatalf("failed probe committed or read source: identity=%q source reads=%d lists=%d target=%#v", settings.values[blobstore.IdentitySettingKey], source.gets, source.lists, target.objects)
				}
			})
		}
	}
}

func TestNamespaceSentinelDetectsEndpointAliasAndCleansUp(t *testing.T) {
	backing := map[string][]byte{}
	source := &aliasStore{
		memoryStore: &memoryStore{identity: "s3|https://storage.internal|bucket|", objects: map[string][]byte{}},
		backing:     backing,
	}
	target := &aliasStore{
		memoryStore: &memoryStore{identity: "s3|https://127.0.0.1:443/|bucket|new", objects: map[string][]byte{}},
		backing:     backing,
		prefix:      "new",
	}
	if err := ensureNamespacesDistinct(t.Context(), source, target, "overlap"); err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("alias overlap error = %v", err)
	}
	if len(backing) != 0 {
		t.Fatalf("sentinel leaked after overlap detection: %#v", backing)
	}
}

func TestExecuteRejectsOverlappingTargetPublicPrivate(t *testing.T) {
	for _, policy := range []string{PolicyMigrateAll, PolicyFresh} {
		t.Run(policy, func(t *testing.T) {
			source := &memoryStore{identity: "s3|endpoint|old|", objects: map[string][]byte{}}
			publicTarget := &memoryStore{identity: "s3|endpoint|shared|nested", objects: map[string][]byte{}}
			privateTarget := &memoryStore{identity: "s3|endpoint|shared|", objects: map[string][]byte{}}
			stage := stagedTarget{ID: "target-overlap", Policy: policy, SourceIdentity: source.Identity(), Phase: transitionPhaseStaged, Values: map[string]string{"artwork.storage_backend": blobstore.BackendS3, "s3.public_bucket": "shared", "s3.private_bucket": "shared"}}
			settings := stagedSettings(t, stage)
			service := New(nil, settings, nil, source, nil)
			service.openPublic = func(map[string]string) (blobstore.Store, error) { return publicTarget, nil }
			service.openPrivate = func(map[string]string) blobstore.Store { return privateTarget }
			service.reconcile = func(context.Context, blobstore.Store, func(float64, string)) (metadata.ArtworkReconcileStats, error) {
				return metadata.ArtworkReconcileStats{}, nil
			}
			_, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{TransitionID: stage.ID, Policy: policy}, func(adminjob.StorageTransitionProgress) {})
			if err == nil || !strings.Contains(err.Error(), "target public and private") {
				t.Fatalf("ExecuteStorageTransition() error = %v, want target overlap", err)
			}
		})
	}
}

func TestFinalFencedPassRecopiesSameSizeReplacement(t *testing.T) {
	base := &memoryStore{identity: "s3|old|public|", objects: map[string][]byte{"tmdb/a.webp": []byte("a")}}
	source := &fencedMemoryStore{memoryStore: base}
	source.onFence = func() { base.objects["tmdb/a.webp"] = []byte("b") }
	target := &memoryStore{identity: "local|target", objects: map[string][]byte{}}
	settings := stagedLocal(t, t.TempDir())
	service := New(nil, settings, nil, source, nil)
	service.openPublic = func(map[string]string) (blobstore.Store, error) { return target, nil }
	if _, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{Policy: PolicyMigrateAll}, func(adminjob.StorageTransitionProgress) {}); err != nil {
		t.Fatal(err)
	}
	if string(target.objects["tmdb/a.webp"]) != "b" || base.gets != 3 {
		t.Fatalf("same-size replacement was not recopied: target=%q source_gets=%d", target.objects["tmdb/a.webp"], base.gets)
	}
}

func TestFencedPassEarlyExitDoesNotDeleteOrphans(t *testing.T) {
	source := &memoryStore{identity: "s3|source|public|", objects: map[string][]byte{
		"tmdb/01.webp": []byte("one"), "tmdb/02.webp": []byte("two"), "tmdb/03.webp": []byte("three"),
	}}
	target := &memoryStore{identity: "s3|target|public|", objects: map[string][]byte{}}
	service := sequential(New(nil, &memorySettings{values: map[string]string{}}, nil, source, nil))
	runID := "orphan-run"
	listings := map[string]objectListing{}
	if _, _, _, err := service.copyPrefixPass(t.Context(), "orphan-early", "public:", source, target, "", func(int, int, string) {}, 0, runID, listings, false); err != nil {
		t.Fatal(err)
	}
	delete(source.objects, "tmdb/03.webp")
	ctx, cancel := context.WithCancel(t.Context())
	_, _, _, err := service.copyPrefixPass(ctx, "orphan-early", "public:", source, target, "", func(current, _ int, _ string) {
		if current == 1 {
			cancel()
		}
	}, 0, runID, listings, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("fenced pass error=%v", err)
	}
	if _, ok := target.objects["tmdb/03.webp"]; !ok {
		t.Fatal("early fenced pass ran orphan cleanup")
	}
}

func TestFinalFencedPassDeletesOnlyCheckpointedTargetOrphans(t *testing.T) {
	base := &memoryStore{identity: "s3|old|public|", objects: map[string][]byte{
		"profile-avatars/u/avatar.webp": []byte("avatar"),
		"tmdb/keep.webp":                []byte("keep"),
	}}
	source := &fencedMemoryStore{memoryStore: base}
	source.onFence = func() { delete(base.objects, "profile-avatars/u/avatar.webp") }
	target := &memoryStore{identity: "local|target", objects: map[string][]byte{"unrelated/existing.webp": []byte("untouched")}}
	settings := stagedLocal(t, t.TempDir())
	service := New(nil, settings, nil, source, nil)
	service.openPublic = func(map[string]string) (blobstore.Store, error) { return target, nil }
	if _, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{Policy: PolicyMigrateAll}, func(adminjob.StorageTransitionProgress) {}); err != nil {
		t.Fatal(err)
	}
	if _, ok := target.objects["profile-avatars/u/avatar.webp"]; ok {
		t.Fatal("avatar deleted from the source between passes remained in the target")
	}
	if string(target.objects["unrelated/existing.webp"]) != "untouched" {
		t.Fatal("pre-existing unrelated target object was modified")
	}
	if string(base.objects["tmdb/keep.webp"]) != "keep" {
		t.Fatal("transition modified source storage")
	}
}

func TestUndeterminedCommitOutcomeKeepsFenceAndRequestsRecoveryRestart(t *testing.T) {
	source := &fencedMemoryStore{memoryStore: &memoryStore{identity: "s3|old|public|", objects: map[string][]byte{"tmdb/a.webp": []byte("a")}}}
	settings := &applyingFlakyReadSettings{memorySettings: stagedLocal(t, t.TempDir()), remainingFailures: 99}
	service := New(nil, settings, nil, source, nil)
	service.commitVerifyAttempts = 2
	service.commitVerifyBackoff = func(context.Context, int) error { return nil }
	lastMessage := ""
	result, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{Policy: PolicyMigrateAll}, func(progress adminjob.StorageTransitionProgress) { lastMessage = progress.Message })
	if err != nil {
		t.Fatalf("undetermined commit outcome returned failure: %v", err)
	}
	if !result.(Result).CommitUnknown {
		t.Fatal("undetermined commit outcome was not surfaced to restart recovery")
	}
	if !source.fenced || source.released {
		t.Fatalf("possibly committed source fence was released: fenced=%t released=%t", source.fenced, source.released)
	}
	if !strings.Contains(lastMessage, "outcome is unknown") {
		t.Fatalf("progress message = %q, want unknown commit recovery guidance", lastMessage)
	}
}

// throttledListStore rejects its first throttled listings the way a provider
// that rate limits requests does.
type throttledListStore struct {
	*memoryStore
	throttled int
}

func (s *throttledListStore) List(ctx context.Context, prefix, cursor string, limit int) ([]blobstore.ObjectInfo, string, error) {
	if s.throttled > 0 {
		s.throttled--
		return nil, "", blobstore.ErrThrottled
	}
	return s.memoryStore.List(ctx, prefix, cursor, limit)
}

// The first pass waits out a throttled listing instead of failing a long copy.
// The final pass holds storage writes, so it fails at once.
func TestThrottledListingRetriesOnlyWhileWritesContinue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := &throttledListStore{memoryStore: &memoryStore{identity: "s3|old|public|", objects: map[string][]byte{"branding/logo.webp": []byte("logo")}}}
		target := &memoryStore{identity: "local|target", objects: map[string][]byte{}}
		service := New(nil, stagedSettings(t, stagedTarget{}), nil, source, nil)
		copyPass := func(finalPass bool) (int, error) {
			copied, _, _, err := service.copyPrefixPass(t.Context(), "throttled", "public:branding", source, target, "branding", func(int, int, string) {}, 0, "run", map[string]objectListing{}, finalPass)
			return copied, err
		}

		source.throttled = 2
		if copied, err := copyPass(false); err != nil || copied != 1 {
			t.Fatalf("first pass = %d, %v; want the object copied after two throttled listings", copied, err)
		}

		source.throttled = 1
		started := time.Now()
		if _, err := copyPass(true); !errors.Is(err, blobstore.ErrThrottled) {
			t.Fatalf("final pass error = %v, want ErrThrottled", err)
		}
		if waited := time.Since(started); waited != 0 {
			t.Fatalf("final pass waited %s while storage writes were paused", waited)
		}
	})
}

func TestCommitFailureDoesNotReconcileAndReleasesFence(t *testing.T) {
	source := &fencedMemoryStore{memoryStore: &memoryStore{identity: "s3|old|public|", objects: map[string][]byte{"tmdb/a.webp": []byte("a")}}}
	baseSettings := stagedLocal(t, t.TempDir())
	settings := &rejectingCommitSettings{memorySettings: baseSettings}
	service := New(nil, settings, nil, source, nil)
	reconciled := false
	service.reconcile = func(context.Context, blobstore.Store, func(float64, string)) (metadata.ArtworkReconcileStats, error) {
		reconciled = true
		return metadata.ArtworkReconcileStats{}, nil
	}
	if _, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{Policy: PolicyMigrateAll}, func(adminjob.StorageTransitionProgress) {}); err == nil {
		t.Fatal("expected commit failure")
	}
	if reconciled {
		t.Fatal("catalog reconciled before a successful commit")
	}
	if !source.released || source.fenced {
		t.Fatalf("source fence not released after commit failure: fenced=%t released=%t", source.fenced, source.released)
	}
}

func TestCopyPrefixRepairsSameSizeCorruptionOnResume(t *testing.T) {
	source := &memoryStore{identity: "source", objects: map[string][]byte{
		"tmdb/a.webp": []byte("right"),
	}}
	target := &memoryStore{identity: "target", objects: map[string][]byte{}}
	service := testService(&memorySettings{values: map[string]string{}}, source)
	if _, _, _, err := service.copyPrefixPass(t.Context(), "transition-1", "public:tmdb", source, target, "tmdb", func(int, int, string) {}, 0, "initial", nil, false); err != nil {
		t.Fatal(err)
	}
	firstGets := source.gets
	target.objects["tmdb/a.webp"] = []byte("wrong") // same length as the verified source object
	if _, _, _, err := service.copyPrefixPass(t.Context(), "transition-1", "public:tmdb", source, target, "tmdb", func(int, int, string) {}, 0, "resumed", nil, false); err != nil {
		t.Fatal(err)
	}
	if source.gets != firstGets+2 {
		t.Fatalf("corrupt object was not recopied: gets %d -> %d", firstGets, source.gets)
	}
	if string(target.objects["tmdb/a.webp"]) != "right" {
		t.Fatalf("target remains corrupt: %q", target.objects["tmdb/a.webp"])
	}
}

func TestFailedTransitionRetainsRecoverableStage(t *testing.T) {
	source := &memoryStore{identity: "s3|old|bucket|", objects: map[string][]byte{"tmdb/a.webp": []byte("a")}, failGet: true}
	settings := stagedLocal(t, t.TempDir())
	_, err := testService(settings, source).ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{Policy: PolicyMigrateAll}, func(adminjob.StorageTransitionProgress) {})
	if err == nil {
		t.Fatal("expected injected copy failure")
	}
	var staged stagedTarget
	if err := json.Unmarshal([]byte(settings.values[StagedTargetSettingKey]), &staged); err != nil {
		t.Fatal(err)
	}
	if staged.Phase != transitionPhaseFailed || !strings.Contains(staged.LastError, "injected read failure") {
		t.Fatalf("stage was not retained for retry: %#v", staged)
	}
}

func TestStartRejectsExistingActiveStorageTransitionWithoutChangingStage(t *testing.T) {
	for _, status := range []string{adminjob.StatusQueued, adminjob.StatusRunning} {
		t.Run(status, func(t *testing.T) {
			stage := stagedTarget{
				ID:             "existing-transition",
				Policy:         PolicyMigrateAll,
				SourceIdentity: "source",
				Phase:          transitionPhaseCopying,
				LastError:      "keep this state",
				Values: map[string]string{
					settingArtworkBackend:   blobstore.BackendLocal,
					settingArtworkLocalPath: "/existing-target",
				},
			}
			settings := stagedSettings(t, stage)
			raw := settings.values[StagedTargetSettingKey]
			jobs := &activeMemoryJobs{job: &models.AdminJob{ID: "active-job", JobType: adminjob.JobTypeStorageTransition, Status: status}}
			service := New(nil, settings, jobs, &memoryStore{identity: "source", objects: map[string][]byte{}}, nil)

			_, _, err := service.Start(t.Context(), 1, StartRequest{Policy: PolicyMigrateAll, Values: stage.Values})
			var conflict *adminjob.ActiveJobConflictError
			if !errors.As(err, &conflict) || conflict.Job == nil || conflict.Job.ID != "active-job" {
				t.Fatalf("Start error = %v, want active job conflict", err)
			}
			if jobs.createCalls != 0 {
				t.Fatalf("Create calls = %d, want 0", jobs.createCalls)
			}
			if settings.values[StagedTargetSettingKey] != string(raw) {
				t.Fatalf("active transition stage changed:\n got %s\nwant %s", settings.values[StagedTargetSettingKey], raw)
			}
		})
	}
}

func TestExecuteRefusesCommittedTransitionAwaitingRestart(t *testing.T) {
	stage := stagedTarget{
		ID:             "committed-transition",
		Policy:         PolicyMigrateAll,
		SourceIdentity: "source",
		Phase:          transitionPhaseRestartPending,
		Values: map[string]string{
			settingArtworkBackend:   blobstore.BackendLocal,
			settingArtworkLocalPath: t.TempDir(),
		},
	}
	settings := stagedSettings(t, stage)
	service := New(nil, settings, memoryJobs{}, &memoryStore{identity: "source", objects: map[string][]byte{}}, nil)

	_, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{TransitionID: stage.ID, Policy: stage.Policy}, func(adminjob.StorageTransitionProgress) {})
	if err == nil || !strings.Contains(err.Error(), "already committed") {
		t.Fatalf("ExecuteStorageTransition error = %v, want committed-stage rejection", err)
	}
	var after stagedTarget
	if err := json.Unmarshal([]byte(settings.values[StagedTargetSettingKey]), &after); err != nil {
		t.Fatal(err)
	}
	if after.Phase != transitionPhaseRestartPending {
		t.Fatalf("phase = %q, want %q", after.Phase, transitionPhaseRestartPending)
	}
}
