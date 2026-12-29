package hub

import (
	"context"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// reportingRendition reports the epochs it began as hls does: one for its
// first, one for each restart, whatever number its first epoch carries.
type reportingRendition struct{ *rendition }

func (r reportingRendition) Decision() livetv.Decision { return livetv.Decision{Plan: r.plan} }
func (r reportingRendition) Stats() livetv.RenditionStats {
	return livetv.RenditionStats{Epochs: 1 + int(r.restarts.Load())}
}

type reportingPackager struct{ *packager }

func (p reportingPackager) Start(ctx context.Context, req livetv.PackageRequest) (livetv.Rendition, error) {
	r, err := p.packager.Start(ctx, req)
	if err != nil {
		return nil, err
	}
	return reportingRendition{r.(*rendition)}, nil
}

// TestEpochsAndReplansAddUpWhenNumberingGoesOn: a replanned rendition
// numbers its epochs on from the last its predecessor served, and the
// ingest's health still counts each epoch once and the replan once.
func TestEpochsAndReplansAddUpWhenNumberingGoesOn(t *testing.T) {
	f := newFixture(t, Config{})
	p, _ := withPackager(f)
	f.parts.Packager = reportingPackager{p}
	f.hub.SetTranscodeAdmitter(func(context.Context, []string) error { return nil })
	attached := f.mustJoin(t, "s1", "c1", f.source(t, 1), "")
	first := <-p.made
	first.restarts.Add(2) // epochs 1, 2 and 3

	f.hub.mu.Lock()
	in := f.hub.byID[attached.IngestID]
	f.hub.mu.Unlock()
	f.hub.setReconnecting(in, false, livetv.StreamInfo{VideoCodec: "mpeg2video", AudioCodec: "ac3"})
	first.end(livetv.ErrStreamChanged)
	var second *rendition
	select {
	case second = <-p.made:
	case <-time.After(5 * time.Second):
		t.Fatal("no rendition after the replan")
	}
	second.restarts.Add(1) // epochs 4 and 5
	if got := second.Epoch(); got != 5 {
		t.Fatalf("the replanned rendition serves epoch %d, want 5", got)
	}
	waitFor(t, func() bool {
		report, ok := f.hub.IngestReport(attached.IngestID)
		return ok && report.Health.Replans == 1
	})
	report, _ := f.hub.IngestReport(attached.IngestID)
	if report.Health.Epochs != 5 || report.Health.Replans != 1 {
		t.Fatalf("health %+v, want 5 epochs and 1 replan", report.Health)
	}
}

// A copy the packager gave up on (an open group of pictures) is planned
// again from the stream info the plan before had: its audio facts are kept.
func TestAReplanKeepsTheStreamsAudioFacts(t *testing.T) {
	f := newFixture(t, Config{})
	p, _ := withPackager(f)
	f.hub.SetTranscodeAdmitter(func(context.Context, []string) error { return nil })
	attached := f.mustJoin(t, "s1", "c1", f.source(t, 1), "")
	first := <-p.made
	f.hub.mu.Lock()
	in := f.hub.byID[attached.IngestID]
	f.hub.mu.Unlock()
	facts := livetv.StreamInfo{VideoCodec: "h264", Width: 1280, Height: 720, AudioCodec: "aac", AudioCoreProfile: livetv.AudioProfileLC,
		AudioSampleRate: 48000, AudioChannels: 2}
	f.hub.setReconnecting(in, false, facts)
	first.end(livetv.ErrStreamChanged)
	planned := <-p.made
	// The packager found the copy unsafe: the stream is the same.
	planned.end(livetv.ErrStreamChanged)
	var again *rendition
	select {
	case again = <-p.made:
	case <-time.After(5 * time.Second):
		t.Fatal("no rendition after the replan")
	}
	for _, r := range []*rendition{planned, again} {
		if got := r.info; got.AudioCodec != "aac" || got.AudioSampleRate != 48000 || got.AudioChannels != 2 ||
			got.AudioCoreProfile != livetv.AudioProfileLC {
			t.Errorf("rendition %s planned from %+v, want the audio facts kept", r.id, got)
		}
	}
}
