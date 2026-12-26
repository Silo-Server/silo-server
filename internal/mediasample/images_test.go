package mediasample

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func imageRequest(toneMap *ToneMap, attempts ...Attempt) Request {
	return Request{
		Input:    "/media/a.mkv",
		At:       &At{Seconds: 42.5},
		Images:   &ImageOutput{ToneMap: toneMap},
		Attempts: attempts,
	}
}

// listingCapabilities returns a capability loader that serves the filters
// named and counts its calls.
func listingCapabilities(calls *atomic.Int32, err error, filters ...string) func(context.Context, string) (Capabilities, error) {
	var listing strings.Builder
	for _, filter := range filters {
		listing.WriteString(" .S. " + filter + " V->V\n")
	}
	return func(context.Context, string) (Capabilities, error) {
		calls.Add(1)
		if err != nil {
			return Capabilities{}, err
		}
		return FilterCapabilities([]byte(listing.String())), nil
	}
}

// fakeImage answers image attempts from a list of results, one per process,
// and records each process's arguments.
type fakeImage struct {
	results []error
	calls   [][]string
}

func (f *fakeImage) exec(_ context.Context, _ string, args []string, _ io.Reader, stdout, stderr io.Writer) error {
	f.calls = append(f.calls, args)
	var err error
	if len(f.calls) <= len(f.results) {
		err = f.results[len(f.calls)-1]
	}
	if err != nil {
		_, _ = io.WriteString(stderr, err.Error())
		return err
	}
	_, _ = stdout.Write([]byte("\xff\xd8jpeg"))
	return nil
}

func TestRunImageRefusesDisallowedSoftwareToneMap(t *testing.T) {
	fake := &fakeImage{}
	tests := []struct {
		name      string
		accel     string
		device    string
		source    tonemap.SourceKind
		hardware  bool
		intel     bool
		wantLoads int32
	}{
		{name: "software unclassified", accel: "none", wantLoads: 0},
		{name: "non-intel vaapi pq", accel: "vaapi", device: "/dev/dri/renderD128", source: tonemap.SourcePQ, hardware: true, intel: false, wantLoads: 0},
		{name: "videotoolbox dv5 without silo_tonemap_vt", accel: "videotoolbox", source: tonemap.SourceDolbyVision, hardware: true, wantLoads: 1},
		{name: "nvenc full range pq without silo_tonemap_cuda", accel: "nvenc", source: tonemap.SourcePQFullRange, hardware: true, wantLoads: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var loads atomic.Int32
			runner := Runner{
				HWAccel:      tt.accel,
				HWDevice:     tt.device,
				Exec:         fake.exec,
				Capabilities: listingCapabilities(&loads, nil, "zscale", "tonemap", "tonemapx", "tonemap_cuda", "tonemap_opencl", "scale_vt", "hwdownload"),
				IsIntelVAAPI: func(string) bool { return tt.intel },
			}
			req := imageRequest(&ToneMap{Source: tt.source}, Attempt{Hardware: tt.hardware})
			_, err := runner.Run(context.Background(), req)
			if Classify(err) != ReasonUnsupported || !errors.Is(err, ErrToneMapUnsupported) || !strings.Contains(err.Error(), "software HDR tone mapping is disabled") {
				t.Fatalf("error %v, want ErrToneMapUnsupported (software HDR tone mapping is disabled)", err)
			}
			if loads.Load() != tt.wantLoads {
				t.Fatalf("capability loads = %d, want %d", loads.Load(), tt.wantLoads)
			}
		})
	}
	if len(fake.calls) != 0 {
		t.Fatalf("%d processes, want none", len(fake.calls))
	}
}

type imageToneMapCase struct {
	name           string
	accel          string
	device         string
	intel          bool
	filters        []string
	toneMap        *ToneMap
	width          int
	bitDepth       int
	wantDecoder    string
	wantArgs       []string
	wantGraphParts []string
	forbidParts    []string
	wantErr        Reason
}

func runImageToneMapCases(t *testing.T, tests []imageToneMapCase) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var loads atomic.Int32
			fake := &fakeImage{}
			runner := Runner{
				FFmpegPath:   "ffmpeg",
				HWAccel:      tt.accel,
				HWDevice:     tt.device,
				Exec:         fake.exec,
				Capabilities: listingCapabilities(&loads, nil, tt.filters...),
				IsIntelVAAPI: func(string) bool { return tt.intel },
			}
			req := Request{
				Input:         "/media/a.mkv",
				At:            &At{Seconds: 42.5},
				Images:        &ImageOutput{Width: tt.width, ToneMap: tt.toneMap},
				VideoBitDepth: tt.bitDepth,
				Attempts:      []Attempt{{Hardware: true}},
			}
			result, err := runner.Run(context.Background(), req)
			if tt.wantErr != "" {
				if Classify(err) != tt.wantErr || len(fake.calls) != 0 {
					t.Fatalf("error %v after %d calls, want %s before ffmpeg", err, len(fake.calls), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if result.Decoder != tt.wantDecoder {
				t.Fatalf("Decoder = %q, want %q", result.Decoder, tt.wantDecoder)
			}
			if len(fake.calls) != 1 {
				t.Fatalf("got %d ffmpeg calls, want 1", len(fake.calls))
			}
			args := fake.calls[0]
			for _, wantArg := range tt.wantArgs {
				if !slices.Contains(args, wantArg) {
					t.Errorf("args %q missing %q", args, wantArg)
				}
			}
			graph := graphOf(args)
			for _, part := range tt.wantGraphParts {
				if !strings.Contains(graph, part) {
					t.Errorf("graph %q missing %q", graph, part)
				}
			}
			for _, forbid := range tt.forbidParts {
				if strings.Contains(graph, forbid) || slices.Contains(args, forbid) {
					t.Errorf("args %q unexpectedly contains %q", args, forbid)
				}
			}
		})
	}
}

func TestRunImageCUDAHardwareToneMap(t *testing.T) {
	stockCUDA := []string{"zscale", "sidedata", "tonemap", "scale_cuda", "hwdownload"}
	jellyfinAll := []string{"zscale", "sidedata", "tonemapx", "tonemap", "scale_cuda", "tonemap_cuda", "hwdownload"}

	runImageToneMapCases(t, []imageToneMapCase{
		{
			name:           "nvenc sdr scaled",
			accel:          "nvenc",
			filters:        stockCUDA,
			width:          300,
			wantDecoder:    "hardware:nvenc",
			wantArgs:       []string{"-init_hw_device", "cuda=cu", "-hwaccel", "cuda", "-hwaccel_output_format", "cuda"},
			wantGraphParts: []string{"scale_cuda=w=min(iw\\,1200):h=-2:interp_algo=bilinear:format=nv12,hwdownload,format=nv12", "scale=trunc(min(iw\\,300)/2)*2:-2:flags=area:out_range=full:out_color_matrix=bt601,format=yuvj420p"},
		},
		{
			name:           "nvenc pq with tonemap_cuda hardware only",
			accel:          "nvenc",
			filters:        jellyfinAll,
			toneMap:        &ToneMap{AllowSoftware: false, Source: tonemap.SourcePQ},
			width:          300,
			wantDecoder:    "hardware:nvenc",
			wantGraphParts: []string{"setparams=range=tv:color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc,tonemap_cuda=tonemap=bt2390:peak=100:format=nv12:p=bt709:t=bt709:m=bt709:r=tv:apply_dovi=0,scale_cuda=w=min(iw\\,1200):h=-2:interp_algo=bilinear:format=nv12,hwdownload,format=nv12"},
			forbidParts:    []string{"tonemapx", "tonemap_vaapi", "procamp_vaapi", "DOVI_RPU_BUFFER"},
		},
		{
			name:           "nvenc dv5 with tonemap_cuda",
			accel:          "nvenc",
			filters:        jellyfinAll,
			toneMap:        &ToneMap{AllowSoftware: false, Source: tonemap.SourceDolbyVision},
			wantDecoder:    "hardware:nvenc",
			wantGraphParts: []string{"tonemap_cuda=tonemap=bt2390:peak=100:format=nv12:p=bt709:t=bt709:m=bt709:r=tv:apply_dovi=1,hwdownload,format=nv12"},
			forbidParts:    []string{"scale_cuda"},
		},
		{
			name:           "nvenc hlg stock ffmpeg without tonemap_cuda scales on gpu before hable",
			accel:          "nvenc",
			filters:        stockCUDA,
			toneMap:        &ToneMap{AllowSoftware: true, Source: tonemap.SourceHLG},
			width:          300,
			wantDecoder:    "hardware:nvenc",
			wantGraphParts: []string{"scale_cuda=w=min(iw\\,1200):h=-2:interp_algo=bilinear:format=p010,hwdownload,format=p010le", "scale=trunc(min(iw\\,300)/2)*2:-2:flags=area,setparams=range=tv:color_primaries=bt2020:color_trc=arib-std-b67:colorspace=bt2020nc,zscale=t=linear:npl=100,format=gbrpf32le,tonemap=hable,zscale=p=bt709:t=bt709:m=bt709:r=tv,format=yuv420p,scale=out_range=full:out_color_matrix=bt601,format=yuvj420p"},
			forbidParts:    []string{"DOVI_RPU_BUFFER", "sidedata", "tonemap_cuda"},
		},
		{
			name:    "nvenc pq stock ffmpeg refused when software disabled",
			accel:   "nvenc",
			filters: stockCUDA,
			toneMap: &ToneMap{AllowSoftware: false, Source: tonemap.SourcePQ},
			wantErr: ReasonUnsupported,
		},
		{
			name:    "nvenc dv5 stock ffmpeg refused without tonemap_cuda or tonemapx",
			accel:   "nvenc",
			filters: stockCUDA,
			toneMap: &ToneMap{AllowSoftware: true, Source: tonemap.SourceDolbyVision},
			wantErr: ReasonUnsupported,
		},
	})
}

func TestRunImageVAAPIQSVAndVideoToolboxToneMap(t *testing.T) {
	jellyfinAll := []string{"zscale", "sidedata", "tonemapx", "tonemap", "scale_vaapi", "hwmap", "tonemap_opencl", "hwdownload"}
	macVT := []string{"zscale", "sidedata", "tonemapx", "tonemap", "scale_vt", "hwdownload"}

	runImageToneMapCases(t, []imageToneMapCase{
		{
			name:           "qsv dv5 uses intel opencl hardware only",
			accel:          "qsv",
			device:         "/dev/dri/renderD128",
			filters:        jellyfinAll,
			toneMap:        &ToneMap{AllowSoftware: false, Source: tonemap.SourceDolbyVision},
			width:          300,
			wantDecoder:    "hardware:qsv",
			wantArgs:       []string{"-init_hw_device", "opencl=ocl@va", "-filter_hw_device", "va"},
			wantGraphParts: []string{"scale_vaapi=w=min(iw\\,1200):h=-2:format=p010,hwmap=derive_device=opencl:mode=read,tonemap_opencl=format=nv12:p=bt709:t=bt709:m=bt709:tonemap=bt2390:peak=100:desat=0:apply_dovi=1,hwdownload,format=nv12"},
			forbidParts:    []string{"procamp_vaapi", "tonemap_vaapi"},
		},
		{
			name:           "intel vaapi hlg uses opencl",
			accel:          "vaapi",
			device:         "/dev/dri/renderD128",
			intel:          true,
			filters:        jellyfinAll,
			toneMap:        &ToneMap{AllowSoftware: false, Source: tonemap.SourceHLG},
			wantDecoder:    "hardware:vaapi",
			wantArgs:       []string{"-init_hw_device", "vaapi=hw:/dev/dri/renderD128", "-init_hw_device", "opencl=ocl@hw", "-filter_hw_device", "hw"},
			wantGraphParts: []string{"setparams=range=tv:color_primaries=bt2020:color_trc=arib-std-b67:colorspace=bt2020nc,scale_vaapi=format=p010,hwmap=derive_device=opencl:mode=read,tonemap_opencl=format=nv12:p=bt709:t=bt709:m=bt709:tonemap=bt2390:peak=100:desat=0:apply_dovi=0,hwdownload,format=nv12"},
			forbidParts:    []string{"procamp_vaapi", "tonemap_vaapi"},
		},
		{
			name:           "non-intel vaapi downloads p010 for software tonemapx",
			accel:          "vaapi",
			device:         "/dev/dri/renderD128",
			intel:          false,
			filters:        jellyfinAll,
			toneMap:        &ToneMap{AllowSoftware: true, Source: tonemap.SourcePQ},
			width:          300,
			wantDecoder:    "hardware:vaapi",
			wantGraphParts: []string{"scale_vaapi=w=min(iw\\,1200):h=-2:format=p010,hwdownload,format=p010le", "tonemapx=tonemap=bt2390:peak=100"},
			forbidParts:    []string{"opencl", "tonemap_vaapi", "procamp_vaapi"},
		},
		{
			name:           "videotoolbox pq uses scale_vt hardware only",
			accel:          "videotoolbox",
			filters:        macVT,
			toneMap:        &ToneMap{AllowSoftware: false, Source: tonemap.SourcePQ},
			bitDepth:       10,
			wantDecoder:    "hardware:videotoolbox",
			wantArgs:       []string{"-hwaccel", "videotoolbox", "-hwaccel_output_format", "videotoolbox_vld"},
			wantGraphParts: []string{"setparams=range=tv:color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc,scale_vt=w=iw:h=ih:color_matrix=bt709:color_primaries=bt709:color_transfer=bt709,hwdownload,format=p010le,format=nv12"},
		},
		{
			name:           "videotoolbox dv5 uses system memory decode and tonemapx",
			accel:          "videotoolbox",
			filters:        macVT,
			toneMap:        &ToneMap{AllowSoftware: true, Source: tonemap.SourceDolbyVision},
			wantDecoder:    "hardware:videotoolbox",
			wantArgs:       []string{"-hwaccel", "videotoolbox"},
			wantGraphParts: []string{"tonemapx=tonemap=bt2390:peak=100:p=bt709:t=bt709:m=bt709:r=tv:format=yuv420p:apply_dovi=1"},
			forbidParts:    []string{"scale_vt", "videotoolbox_vld"},
		},
		{
			name:           "qsv full range pq downloads p010 for software tonemap",
			accel:          "qsv",
			device:         "/dev/dri/renderD128",
			filters:        jellyfinAll,
			toneMap:        &ToneMap{AllowSoftware: true, Source: tonemap.SourcePQFullRange},
			wantDecoder:    "hardware:qsv",
			wantGraphParts: []string{"scale_vaapi=format=p010,hwdownload,format=p010le,setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc,tonemapx=tonemap=bt2390:peak=100"},
			forbidParts:    []string{"opencl", "range=tv"},
		},
	})
}

// FFmpeg can report a read error but still exit zero. An empty image in
// that case must not tell the chapter worker that the video has ended.
func TestImageReadErrorIsNotAnEmptySeek(t *testing.T) {
	for _, exit := range []bool{false, true} {
		runner := Runner{Exec: fakeExec(func(_ context.Context, _ []string, _, stderr io.Writer) error {
			_, _ = io.WriteString(stderr, "Input/output error\n")
			if exit {
				_, _ = io.WriteString(stderr, "Nothing was written because a stream received no packets.\n")
				return errors.New("exit status 234")
			}
			return nil
		})}
		_, err := runner.Run(t.Context(), imageRequest(nil))
		var failure *Error
		if !errors.As(err, &failure) || failure.Reason == ReasonEmpty || !strings.Contains(err.Error(), "Input/output error") {
			t.Errorf("nonzero exit=%v: lost read error: %v", exit, err)
		}
	}
}
