package chapterthumbs

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"
)

// TestMountRefusalSendsTheFilesLaterFramesLocal: once a node's mount refuses a
// file's source, the file's later frames are extracted locally without asking
// that node again. Another file still goes to the node.
func TestMountRefusalSendsTheFilesLaterFramesLocal(t *testing.T) {
	remote := &testRemoteFrameExtractor{
		reason: chapterThumbnailNodeUnavailableReason,
		err:    &remoteStatusError{status: http.StatusConflict, message: "source mount mismatch"},
	}
	pool := nodepooltest.NewTranscodePool()
	pool.SetNodes([]*nodepool.Node{{ID: 1, URL: "http://node-1", Enabled: true, Healthy: true}})
	localRuns := 0
	s := &Service{
		settings: testSettingsReader{values: map[string]string{
			chapterThumbnailExecutionSetting: chapterThumbnailExecutionPreferTranscode,
		}},
		transcodePool:      pool,
		remoteReservations: &nodepool.Reservations{},
		remoteExtractor:    remote,
		nodeKeys:           nodeauthtest.NodeKey("secret"),
		sourceGrants:       fakeFileGranter{},
		runFFmpegFrameExtractFunc: func(context.Context, string, []string) ([]byte, error) {
			localRuns++
			return []byte("frame"), nil
		},
	}

	refused := &models.MediaFile{FilePath: "/unmounted/show.mkv"}
	for chapter := range 3 {
		data, reason, err := s.extractFrameAtWidth(t.Context(), refused, float64(chapter*60), chapterThumbnailHDRPolicyDisabled, 320)
		if err != nil || string(data) != "frame" {
			t.Fatalf("chapter %d = (%q, %q, %v), want the local frame", chapter, data, reason, err)
		}
	}
	if len(remote.requests) != 1 || localRuns != 3 {
		t.Fatalf("after a mount refusal: %d node requests and %d local extractions for 3 frames, want 1 and 3", len(remote.requests), localRuns)
	}

	if _, _, err := s.extractFrameAtWidth(t.Context(), &models.MediaFile{FilePath: "/mounted/movie.mkv"}, 0, chapterThumbnailHDRPolicyDisabled, 320); err != nil {
		t.Fatalf("another file: %v", err)
	}
	if len(remote.requests) != 2 {
		t.Fatalf("another file made %d node requests in all, want 2: the refusal is only for the file it named", len(remote.requests))
	}
}

// TestOtherNodeFailuresAreAskedAgain: a node failure other than a mount
// refusal says nothing about the next frame. A node answers 503 while it
// drains, and while its mount is not answering (hung, or waiting on a macOS
// prompt): the frame is extracted locally, and the file's next frame goes to
// the node again, which extracts it once its mount answers.
func TestOtherNodeFailuresAreAskedAgain(t *testing.T) {
	remote := &testRemoteFrameExtractor{
		reason: chapterThumbnailNodeUnavailableReason,
		err:    &remoteStatusError{status: http.StatusServiceUnavailable, message: "this node's mount is not answering; its log says why"},
	}
	pool := nodepooltest.NewTranscodePool()
	pool.SetNodes([]*nodepool.Node{{ID: 1, URL: "http://node-1", Enabled: true, Healthy: true}})
	localRuns := 0
	s := &Service{
		settings: testSettingsReader{values: map[string]string{
			chapterThumbnailExecutionSetting: chapterThumbnailExecutionPreferTranscode,
		}},
		transcodePool:      pool,
		remoteReservations: &nodepool.Reservations{},
		remoteExtractor:    remote,
		nodeKeys:           nodeauthtest.NodeKey("secret"),
		sourceGrants:       fakeFileGranter{},
		runFFmpegFrameExtractFunc: func(context.Context, string, []string) ([]byte, error) {
			localRuns++
			return []byte("local frame"), nil
		},
	}
	file := &models.MediaFile{FilePath: "/media/show.mkv"}
	data, reason, err := s.extractFrameAtWidth(t.Context(), file, 0, chapterThumbnailHDRPolicyDisabled, 320)
	if err != nil || string(data) != "local frame" {
		t.Fatalf("frame while the node answers 503 = (%q, %q, %v), want the local frame", data, reason, err)
	}

	remote.data, remote.reason, remote.err = []byte("node frame"), "", nil
	data, reason, err = s.extractFrameAtWidth(t.Context(), file, 60, chapterThumbnailHDRPolicyDisabled, 320)
	if err != nil || string(data) != "node frame" {
		t.Fatalf("next frame once the node answers = (%q, %q, %v), want the node's frame", data, reason, err)
	}
	if len(remote.requests) != 2 || localRuns != 1 {
		t.Fatalf("%d node requests and %d local extractions for 2 frames, want 2 and 1", len(remote.requests), localRuns)
	}
}

// TestMountRefusalLapses: a refusal is forgotten after mountRefusalTTL, so a
// mount the admin fixed is used again.
func TestMountRefusalLapses(t *testing.T) {
	var refusals mountRefusals
	node := &nodepool.Node{URL: "http://node-1"}
	other := &nodepool.Node{URL: "http://node-2"}
	now := time.Date(2026, 12, 1, 5, 0, 0, 0, time.UTC)
	refusals.note(node, "/unmounted/show.mkv", now)

	kept, refused := refusals.without([]*nodepool.Node{node, other}, "/unmounted/show.mkv", now.Add(mountRefusalTTL-time.Second))
	if !refused || len(kept) != 1 || kept[0] != other {
		t.Fatalf("before the refusal lapses: kept %v (refused %v), want only node-2", kept, refused)
	}
	kept, refused = refusals.without([]*nodepool.Node{node, other}, "/unmounted/show.mkv", now.Add(mountRefusalTTL))
	if refused || len(kept) != 2 {
		t.Fatalf("once the refusal lapses: kept %v (refused %v), want both nodes", kept, refused)
	}
}

// TestMountRefusalUnderTranscodeOnlyAsksTheNodeAgain: without a local
// fallback, a refused file's frames still go to the node. Each fails with the
// node's answer for that file, never ErrExtractionUnavailable, which would stop
// a whole extras or frame-poster pass, and a mount fixed meanwhile is used.
func TestMountRefusalUnderTranscodeOnlyAsksTheNodeAgain(t *testing.T) {
	remote := &testRemoteFrameExtractor{
		reason: chapterThumbnailNodeUnavailableReason,
		err:    &remoteStatusError{status: http.StatusConflict, message: "source mount mismatch"},
	}
	pool := nodepooltest.NewTranscodePool()
	pool.SetNodes([]*nodepool.Node{{ID: 1, URL: "http://node-1", Enabled: true, Healthy: true}})
	s := &Service{
		settings: testSettingsReader{values: map[string]string{
			chapterThumbnailExecutionSetting: chapterThumbnailExecutionTranscodeOnly,
		}},
		transcodePool:      pool,
		remoteReservations: &nodepool.Reservations{},
		remoteExtractor:    remote,
		nodeKeys:           nodeauthtest.NodeKey("secret"),
		sourceGrants:       fakeFileGranter{},
	}
	file := &models.MediaFile{FilePath: "/unmounted/movie.mkv"}
	for attempt := range 2 {
		if _, err := s.ExtractStill(t.Context(), file, 60); err == nil || errors.Is(err, ErrExtractionUnavailable) {
			t.Fatalf("attempt %d = %v, want the node's refusal for this file", attempt, err)
		}
	}
	if len(remote.requests) != 2 {
		t.Fatalf("%d node requests for 2 attempts, want 2", len(remote.requests))
	}
}
