package storagetransition

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/blobstore"
)

func TestCancelRequeuedCopyingStageAllowsNewTarget(t *testing.T) {
	sourceDir := t.TempDir()
	sourceIdentity, err := blobstore.LocalIdentity(sourceDir)
	if err != nil {
		t.Fatal(err)
	}
	oldTarget := t.TempDir()
	stage := stagedTarget{
		ID: "interrupted-copy", Policy: PolicyFresh, SourceIdentity: sourceIdentity,
		Phase:  transitionPhaseCopying,
		Values: map[string]string{settingArtworkBackend: blobstore.BackendLocal, settingArtworkLocalPath: oldTarget},
	}
	raw, err := json.Marshal(stage)
	if err != nil {
		t.Fatal(err)
	}
	settings := &memorySettings{values: map[string]string{
		settingArtworkBackend: blobstore.BackendLocal, settingArtworkLocalPath: sourceDir,
		StagedTargetSettingKey: string(raw),
	}}
	service := New(nil, settings, memoryJobs{}, &memoryStore{identity: sourceIdentity, objects: map[string][]byte{}}, nil)
	if err := service.CancelStorageTransition(t.Context(), adminjob.StorageTransitionRequest{TransitionID: stage.ID}); err != nil {
		t.Fatal(err)
	}
	var canceled stagedTarget
	if err := json.Unmarshal([]byte(settings.values[StagedTargetSettingKey]), &canceled); err != nil {
		t.Fatal(err)
	}
	if canceled.Phase != transitionPhaseFailed {
		t.Fatalf("canceled stage phase = %q, want failed", canceled.Phase)
	}
	if err := service.commit(t.Context(), stage, sourceIdentity, false, "", false); err == nil {
		t.Fatal("old worker committed after the stage was canceled")
	}
	if settings.values[blobstore.IdentitySettingKey] != "" {
		t.Fatal("canceled worker changed the active storage identity")
	}
	newTarget := t.TempDir()
	if _, _, err := service.Start(t.Context(), 1, StartRequest{Policy: PolicyFresh, Values: map[string]string{settingArtworkLocalPath: newTarget}}); err != nil {
		t.Fatalf("new destination rejected after canceling a requeued copy: %v", err)
	}
}

func TestCopyRejectsDestinationsOverlappingOppositeSource(t *testing.T) {
	for _, overlap := range []string{"public target", "private target"} {
		t.Run(overlap, func(t *testing.T) {
			publicSource := &memoryStore{identity: "s3|endpoint|public-old|", objects: map[string][]byte{"branding/logo.webp": []byte("public")}}
			privateSource := &memoryStore{identity: "s3|endpoint|private-old|", objects: map[string][]byte{"profile-avatars/u/avatar.webp": []byte("private")}}
			publicTarget := &memoryStore{identity: "s3|endpoint|public-new|", objects: map[string][]byte{}}
			privateTarget := &memoryStore{identity: "s3|endpoint|private-new|", objects: map[string][]byte{}}
			if overlap == "public target" {
				publicTarget = privateSource
			} else {
				privateTarget = publicSource
			}
			stage := stagedTarget{ID: "cross-source", Policy: PolicyMigrateAll, SourceIdentity: publicSource.Identity(), Phase: transitionPhaseStaged, Values: map[string]string{settingArtworkBackend: blobstore.BackendS3, settingPrivateBucket: "private-new"}}
			settings := stagedSettings(t, stage)
			service := New(nil, settings, nil, publicSource, privateSource)
			service.openPublic = func(map[string]string) (blobstore.Store, error) { return publicTarget, nil }
			service.openPrivate = func(map[string]string) blobstore.Store { return privateTarget }
			_, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{TransitionID: stage.ID, Policy: stage.Policy}, func(adminjob.StorageTransitionProgress) {})
			if err == nil || !strings.Contains(err.Error(), "overlap") {
				t.Fatalf("expected overlap rejection before copying, got %v; public source=%v private source=%v", err, publicSource.objects, privateSource.objects)
			}
			if publicSource.puts != 0 || privateSource.puts != 0 || publicSource.lists != 0 || privateSource.lists != 0 {
				t.Fatal("copy touched a source namespace before rejecting the overlap")
			}
		})
	}
}

func TestNestedPublicSourceCannotAliasPrivateArtifactPrefix(t *testing.T) {
	// Both source views name the same physical diagnostics/1/report.zip
	// object: the public client strips its diagnostics/ key prefix, while the
	// private client is rooted at the bucket. It must never enter public S3.
	publicSource := &memoryStore{identity: "s3|endpoint|shared|diagnostics", objects: map[string][]byte{
		"1/report.zip": []byte("private diagnostic"),
	}}
	privateSource := &memoryStore{identity: "s3|endpoint|shared|", objects: map[string][]byte{
		"diagnostics/1/report.zip": []byte("private diagnostic"),
	}}
	publicTarget := &memoryStore{identity: "s3|endpoint|new-public|", objects: map[string][]byte{}}
	privateTarget := &memoryStore{identity: "s3|endpoint|new-private|", objects: map[string][]byte{}}
	stage := stagedTarget{ID: "nested-operational", SourceIdentity: publicSource.Identity(), Values: map[string]string{settingArtworkBackend: blobstore.BackendS3}}
	service := New(nil, &memorySettings{values: map[string]string{}}, nil, publicSource, privateSource)
	_, err := service.copyTransitionData(t.Context(), stage, PolicyMigrateAll, publicTarget, privateTarget, true, true, true, "run", nil, false, func(int, int, string) {})
	if len(publicTarget.objects) != 0 {
		t.Errorf("private diagnostic was copied to public target: %v", publicTarget.objects)
	}
	if err == nil || !strings.Contains(err.Error(), "overlaps private operational namespace") {
		t.Fatalf("ambiguous public source prefix error = %v", err)
	}
}
