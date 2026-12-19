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

func TestBuildImageArgsRejectsWhatCannotRun(t *testing.T) {
	tests := []struct {
		name     string
		toneMap  bool
		hardware bool
		hw       hardwareDecode
		plan     imageToneMapPlan
		want     string
	}{
		{name: "vaapi without a device", hardware: true, hw: hardwareDecode{Accel: "vaapi"}, want: "vaapi requires a render device"},
		{name: "qsv without a device", hardware: true, hw: hardwareDecode{Accel: "qsv"}, want: "qsv requires a render device"},
		{name: "unknown accelerator", hardware: true, hw: hardwareDecode{Accel: "unknown"}, want: `does not support "unknown"`},
		{name: "hdr without a plan", toneMap: true, want: "requires a tone-map plan"},
		{name: "software tone map without a chain", toneMap: true, plan: imageToneMapPlan{mode: imageToneMapSoftware}, want: "requires a software tone-map filter"},
		{name: "videotoolbox tone map without a chain", toneMap: true, hardware: true, hw: hardwareDecode{Accel: "videotoolbox"}, plan: imageToneMapPlan{mode: imageToneMapSoftware}, want: "requires a software tone-map filter"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var toneMap *ToneMap
			if tt.toneMap {
				toneMap = &ToneMap{AllowSoftware: true}
			}
			_, err := buildImageArgs(imageRequest(toneMap), Attempt{Hardware: tt.hardware}, tt.hw, tt.plan)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %v, want containing %q", err, tt.want)
			}
		})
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

func TestRunFallbackDecidesWhetherToMoveOn(t *testing.T) {
	invalid := errors.New("[h264 @ 0x1] Invalid NAL unit size (1234 > 99).")
	fake := &fakeImage{results: []error{invalid, nil}}
	runner := Runner{HWAccel: "vaapi", HWDevice: "/dev/dri/renderD128", Exec: fake.exec}
	if _, err := runner.Run(context.Background(), imageRequest(nil, Attempt{Hardware: true}, Attempt{})); err != nil || len(fake.calls) != 2 {
		t.Fatalf("without Fallback: error %v after %d processes, want the software attempt's frame", err, len(fake.calls))
	}

	fake = &fakeImage{results: []error{invalid, nil}}
	var seen []AttemptError
	runner.Exec = fake.exec
	runner.Fallback = func(attempt Attempt, failure AttemptError) bool {
		seen = append(seen, failure)
		return !attempt.Hardware || failure.Cause() != ReasonInvalidData
	}
	_, err := runner.Run(context.Background(), imageRequest(nil, Attempt{Hardware: true}, Attempt{}))
	if Classify(err) != ReasonInvalidData || len(fake.calls) != 1 || len(seen) != 1 || seen[0].Decoder != "hardware:vaapi" {
		t.Fatalf("error %v after %d processes and %d Fallback calls, want invalid data after one", err, len(fake.calls), len(seen))
	}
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

func TestRunImageUsesSiloFFmpegToneMapFilters(t *testing.T) {
	cases := []imageToneMapCase{
		{
			name:        "nvenc full range pq uses silo_tonemap_cuda",
			accel:       "nvenc",
			filters:     []string{"silo_tonemap_cuda", "tonemap_cuda", "scale_cuda", "hwdownload"},
			toneMap:     &ToneMap{AllowSoftware: false, Source: tonemap.SourcePQFullRange},
			width:       300,
			wantDecoder: "hardware:nvenc",
			wantGraphParts: []string{
				"silo_tonemap_cuda=tonemap=bt2390:format=nv12:p=bt709:t=bt709:m=bt709:r=tv:apply_dovi=0",
				"scale_cuda=w=min(iw\\,1200):h=-2:interp_algo=bilinear:format=nv12",
				"hwdownload,format=nv12",
			},
		},
		{
			name:        "qsv full range pq uses silo_tonemap_opencl",
			accel:       "qsv",
			device:      "/dev/dri/renderD128",
			intel:       true,
			filters:     []string{"silo_tonemap_opencl", "tonemap_opencl", "hwmap", "scale_vaapi", "hwdownload"},
			toneMap:     &ToneMap{AllowSoftware: false, Source: tonemap.SourcePQFullRange},
			width:       300,
			wantDecoder: "hardware:qsv",
			wantGraphParts: []string{
				"scale_vaapi=w=min(iw\\,1200):h=-2:format=p010",
				"hwmap=derive_device=opencl:mode=read",
				"silo_tonemap_opencl=tonemap=bt2390:format=nv12:p=bt709:t=bt709:m=bt709:r=tv:apply_dovi=0",
			},
		},
		{
			name:        "videotoolbox dv5 uses silo_tonemap_vt with direct nv12 download",
			accel:       "videotoolbox",
			filters:     []string{"silo_tonemap_vt", "scale_vt", "hwdownload"},
			toneMap:     &ToneMap{AllowSoftware: false, Source: tonemap.SourceDolbyVision},
			bitDepth:    10,
			wantDecoder: "hardware:videotoolbox",
			wantGraphParts: []string{
				"silo_tonemap_vt=tonemap=bt2390:format=nv12:p=bt709:t=bt709:m=bt709:r=tv:apply_dovi=1",
				"hwdownload,format=nv12",
			},
		},
		{
			name:        "software unclassified prefers silo_tonemap",
			accel:       "none",
			filters:     []string{"silo_tonemap", "tonemapx", "zscale", "tonemap"},
			toneMap:     &ToneMap{AllowSoftware: true},
			wantDecoder: "software",
			wantGraphParts: []string{
				"silo_tonemap=tonemap=bt2390:format=yuv420p:p=bt709:t=bt709:m=bt709:r=tv",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var loads atomic.Int32
			fake := &fakeImage{}
			runner := Runner{
				HWAccel:      tc.accel,
				HWDevice:     tc.device,
				Exec:         fake.exec,
				Capabilities: listingCapabilities(&loads, nil, tc.filters...),
				IsIntelVAAPI: func(string) bool { return tc.intel },
			}
			attempt := Attempt{Hardware: tc.accel != "none"}
			req := Request{
				Input:         "/media/hdr.mkv",
				At:            &At{Seconds: 10},
				VideoBitDepth: tc.bitDepth,
				Images:        &ImageOutput{Width: tc.width, ToneMap: tc.toneMap},
				Attempts:      []Attempt{attempt},
			}
			res, err := runner.Run(t.Context(), req)
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if res.Decoder != tc.wantDecoder {
				t.Fatalf("Decoder = %q, want %q", res.Decoder, tc.wantDecoder)
			}
			if len(fake.calls) != 1 {
				t.Fatalf("calls = %d, want 1", len(fake.calls))
			}
			joined := strings.Join(fake.calls[0], " ")
			for _, part := range tc.wantGraphParts {
				if !strings.Contains(joined, part) {
					t.Fatalf("args missing %q:\n%s", part, joined)
				}
			}
		})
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
			name:           "nvenc sdr full res",
			accel:          "nvenc",
			device:         "0",
			filters:        stockCUDA,
			wantDecoder:    "hardware:nvenc",
			wantArgs:       []string{"-init_hw_device", "cuda=cu:0", "-filter_hw_device", "cu", "-hwaccel", "cuda", "-hwaccel_output_format", "cuda"},
			wantGraphParts: []string{"scale_cuda=format=nv12,hwdownload,format=nv12", "out_range=full:out_color_matrix=bt601,format=yuvj420p"},
		},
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
		{
			name:    "nvenc scaled tonemap_cuda refused when scale_cuda missing and software disabled",
			accel:   "nvenc",
			filters: []string{"zscale", "tonemap", "tonemap_cuda", "hwdownload"},
			toneMap: &ToneMap{AllowSoftware: false, Source: tonemap.SourcePQ},
			width:   300,
			wantErr: ReasonUnsupported,
		},
		{
			name:           "nvenc legacy unclassified source defaults to hdr10 hardware tone map",
			accel:          "nvenc",
			filters:        jellyfinAll,
			toneMap:        &ToneMap{AllowSoftware: false},
			wantDecoder:    "hardware:nvenc",
			wantGraphParts: []string{"setparams=range=tv:color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc,tonemap_cuda=tonemap=bt2390:peak=100:format=nv12:p=bt709:t=bt709:m=bt709:r=tv:apply_dovi=0,hwdownload,format=nv12"},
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
			name:           "intel vaapi sdr bt2020 uses zscale gamut conversion even when software tone map disabled",
			accel:          "vaapi",
			device:         "/dev/dri/renderD128",
			intel:          true,
			filters:        jellyfinAll,
			toneMap:        &ToneMap{AllowSoftware: false, Source: tonemap.SourceSDRBT2020},
			wantDecoder:    "hardware:vaapi",
			wantGraphParts: []string{"scale_vaapi=format=p010,hwdownload,format=p010le,setparams=range=tv:color_primaries=bt2020:color_trc=bt709:colorspace=bt2020nc,zscale=p=bt709:t=bt709:m=bt709:r=tv,format=yuv420p"},
			forbidParts:    []string{"opencl", "tonemap_vaapi", "tonemapx"},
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
		{
			name:           "qsv legacy unclassified source defaults to hdr10 opencl hardware tone map",
			accel:          "qsv",
			device:         "/dev/dri/renderD128",
			filters:        jellyfinAll,
			toneMap:        &ToneMap{AllowSoftware: false},
			wantDecoder:    "hardware:qsv",
			wantGraphParts: []string{"setparams=range=tv:color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc,scale_vaapi=format=p010,hwmap=derive_device=opencl:mode=read,tonemap_opencl=format=nv12:p=bt709:t=bt709:m=bt709:tonemap=bt2390:peak=100:desat=0:apply_dovi=0,hwdownload,format=nv12"},
		},
	})
}

func TestRunImageSoftwareSDRBaseLayerAllowedWhenSoftwareToneMapDisabled(t *testing.T) {
	var loads atomic.Int32
	fake := &fakeImage{}
	runner := Runner{
		FFmpegPath:   "ffmpeg",
		HWAccel:      "none",
		Exec:         fake.exec,
		Capabilities: listingCapabilities(&loads, nil, "zscale", "tonemap"),
	}
	req := imageRequest(&ToneMap{AllowSoftware: false, Source: tonemap.SourceSDRBT2020}, Attempt{})
	result, err := runner.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("Run() error = %v, want SDR base layer gamut conversion allowed", err)
	}
	if result.Decoder != "software" || len(fake.calls) != 1 {
		t.Fatalf("Decoder=%q calls=%d, want software and 1 call", result.Decoder, len(fake.calls))
	}
	graph := graphOf(fake.calls[0])
	if !strings.Contains(graph, "setparams=range=tv:color_primaries=bt2020:color_trc=bt709:colorspace=bt2020nc,zscale=p=bt709:t=bt709:m=bt709:r=tv,format=yuv420p") {
		t.Fatalf("unexpected graph: %q", graph)
	}
}

// Stock FFmpeg 6.1 lists tonemap_opencl without bt2390 or apply_dovi. Intel
// QSV/VAAPI must bypass OpenCLToneMapFilter when the filter lacks Jellyfin's
// extensions, using P010 download + software conversion when permitted or
// refusing before exec when software tone mapping is disabled.
func TestRunImageSkipsStockOpenCLWithoutJellyfinOptions(t *testing.T) {
	filters := filtersFixture +
		" .S. zscale            V->V       Apply resizing, colorspace and bit depth conversion.\n" +
		" ... tonemap           V->V       Conversion to/from different dynamic ranges.\n" +
		" ... scale_vaapi       V->V       Scale to/from different pixel formats.\n" +
		" ... hwmap             V->V       Map hardware frames\n" +
		" ... tonemap_opencl    V->V       Perform HDR to SDR conversion with tonemapping.\n" +
		" ... hwdownload        V->V       Download a hardware frame to a normal frame\n"
	stockOpenCLHelp := "Filter tonemap_opencl\ntonemap_opencl AVOptions:\n" +
		"   tonemap           <int>        ..FV....... tonemap algorithm selection (from 0 to 6) (default none)\n" +
		"     hable           5            ..FV.......\n" +
		"     mobius          6            ..FV.......\n"
	capsCache.Lock()
	previous := capsCache.list
	capsCache.list = func(_ context.Context, _ string, _ []byte, args ...string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "-hide_banner -filters":
			return []byte(filters), nil
		case "-hide_banner -muxers":
			return []byte(muxersFixture), nil
		case "-hide_banner -h muxer=chromaprint":
			return []byte(chromaprintHelpFixture), nil
		case "-hide_banner -h filter=tonemap_opencl":
			return []byte(stockOpenCLHelp), nil
		default:
			return []byte(concatCheckFixture), errors.New("exit status 254")
		}
	}
	capsCache.Unlock()
	InvalidateCapabilities()
	t.Cleanup(func() {
		capsCache.Lock()
		capsCache.list = previous
		capsCache.Unlock()
		InvalidateCapabilities()
	})
	binary := fakeBinary(t)

	t.Run("falls back to p010 download and software hable when allowed", func(t *testing.T) {
		fake := &fakeImage{}
		runner := Runner{
			FFmpegPath: binary,
			HWAccel:    "qsv",
			HWDevice:   "/dev/dri/renderD128",
			Exec:       fake.exec,
		}
		req := imageRequest(&ToneMap{AllowSoftware: true, Source: tonemap.SourcePQ}, Attempt{Hardware: true})
		req.Images.Width = 300
		if _, err := runner.Run(context.Background(), req); err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		graph := graphOf(fake.calls[0])
		if strings.Contains(graph, "tonemap_opencl") || !strings.Contains(graph, "scale_vaapi=w=min(iw\\,1200):h=-2:format=p010,hwdownload,format=p010le") || !strings.Contains(graph, "tonemap=hable") {
			t.Fatalf("unexpected graph for stock OpenCL fallback: %q", graph)
		}
	})

	t.Run("refuses pre-exec when software tone mapping disabled", func(t *testing.T) {
		fake := &fakeImage{}
		runner := Runner{
			FFmpegPath:   binary,
			HWAccel:      "vaapi",
			HWDevice:     "/dev/dri/renderD128",
			Exec:         fake.exec,
			IsIntelVAAPI: func(string) bool { return true },
		}
		req := imageRequest(&ToneMap{AllowSoftware: false, Source: tonemap.SourcePQ}, Attempt{Hardware: true})
		_, err := runner.Run(context.Background(), req)
		if Classify(err) != ReasonUnsupported || !errors.Is(err, ErrToneMapUnsupported) || len(fake.calls) != 0 {
			t.Fatalf("err=%v calls=%d, want ErrToneMapUnsupported before ffmpeg", err, len(fake.calls))
		}
	})
}

func TestRunImageCUDAFallsBackToSoftwareOnUnsupportedCodec(t *testing.T) {
	var loads atomic.Int32
	fake := &fakeImage{
		results: []error{
			errors.New("[h264 @ 0x1] Failed setup for format cuda: hwaccel initialisation returned error."),
			nil,
		},
	}
	runner := Runner{
		FFmpegPath:   "ffmpeg",
		HWAccel:      "nvenc",
		Exec:         fake.exec,
		Capabilities: listingCapabilities(&loads, nil, "zscale", "tonemap", "scale_cuda"),
	}
	req := Request{
		Input:    "/media/hi10p.mkv",
		At:       &At{Seconds: 10},
		Images:   &ImageOutput{Width: 300, ToneMap: &ToneMap{AllowSoftware: true, Source: tonemap.SourcePQ}},
		Attempts: []Attempt{{Hardware: true}, {}},
	}
	result, err := runner.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Decoder != "software" || len(fake.calls) != 2 || loads.Load() != 1 {
		t.Fatalf("Decoder=%q calls=%d capLoads=%d; want software, 2 calls, 1 cached cap load", result.Decoder, len(fake.calls), loads.Load())
	}
	if !slices.Contains(fake.calls[0], "cuda") || slices.Contains(fake.calls[1], "cuda") {
		t.Fatalf("unexpected fallback args:\nfirst:  %q\nsecond: %q", fake.calls[0], fake.calls[1])
	}
}
