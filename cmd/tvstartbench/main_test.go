package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/startbench"
)

func TestRunRefusesWhatWouldLeakOrMeasureWrong(t *testing.T) {
	t.Setenv("SILO_ADMIN_USER", "admin")
	t.Setenv("SILO_ADMIN_PASSWORD", "sekrit")
	for want, given := range map[string][]string{
		"-via, item 1: give playlist": {"-via", "http://admin:sekrit@proxy/get.php?password=sekrit"}, // its name was forgotten
		"-via, item 1: give an http":  {"-via", "proxy=http://admin:sekrit@proxy/m3u"},
		// A comma in an address makes two of it.
		"-via, item 2: give an http":     {"-via", "proxy=http://proxy/m3u?of=1,sekrit=2"},
		"-watch":                         {"-watch", "80s"},                                                    // longer than a clip goes on
		"-zap switches between channels": {"-zap", "-formats", "h264-1080p30-aac", "-deliveries", "live,live"}, // to itself
		"-zap allows ":                   {"-zap", "-cold", "31s"},                                             // its session would be over
		"-cold must be at least 13s":     {"-cold", (livetv.GracePeriod + time.Second/2).String()},             // just closed
		// What the server refuses, but only once live TV is on.
		"-advertise: ":                     {"-advertise", "http://127.0.0.1:5130"},
		"-via, item 1: the server refuses": {"-via", "local=tuner:http://localhost:9191/hdhr"},
		"name is too l":                    {"-via", strings.Repeat("n", 200) + "=http://proxy/m3u"},
		// What is typed in the wrong place can be a secret too. Eight arguments come first.
		"argument 11 after the command is not a flag":  {"-via", "playlist,", "demo=http://proxy/playlist?token=sekrit"},
		"argument 9 after the command is not a flag":   {"---token=sekrit"},
		"argument 9 after the command: unknown":        {"-token=sekrit"},
		"argument 10 after the command: unknown":       {"-rounds", "http://proxy/playlist?token=sekrit"},
		"-formats, item 2: ":                           {"-formats", "h264-1080p30-aac,http://proxy/playlist?token=sekrit"},
		"-deliveries, item 3: ":                        {"-deliveries", "live,live,sekrit"},
		"-parts takes ":                                {"-parts", "sekrit"},
		"-server: give an http":                        {"-server", "http://silo:sekrit"},
		"-server: must not include":                    {"-server", "http://silo?token=sekrit"},
		"-advertise: must not include":                 {"-advertise", "http://bench:5130?token=sekrit"},
		"ac3: no such file or directory; generate the": {"-clips", "/sekrit", "-formats", "mpeg2-1080i-ac3"},
	} {
		// There are no clips here: what is not refused for its own reason stops at that.
		args := append([]string{"-server", "http://127.0.0.1:1", "-clips", t.TempDir(), "-advertise", "http://bench:5130", "-out", filepath.Join(t.TempDir(), "o.jsonl")}, given...)
		printed, err := printing(t, func() error { return run(args) })
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error()+printed, "sekrit") {
			t.Errorf("%q: %v, printed %q, want it refused for %q", given, err, printed, want)
		}
	}
	// A directory, with a clip that is none.
	dir := filepath.Join(t.TempDir(), "sekrit")
	clip := startbench.Channel{Format: startbench.Formats[0]}
	if err := errors.Join(os.Mkdir(dir, 0o700), os.WriteFile(filepath.Join(dir, clip.Format.Name+".ts"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	for want, does := range map[string]func() error{
		"argument 2 after the command: no such file":                func() error { return compare([]string{os.DevNull, "http://proxy/sekrit"}) },
		"argument 1 after the command: is a directory":              func() error { return report([]string{dir}) },
		"-listen: cannot be used":                                   func() error { return source{listenOn: new("proxy:sekrit")}.listen(t.Context(), nil) },
		"-listen: missing port":                                     func() error { return source{listenOn: new("sekrit")}.listen(t.Context(), nil) },
		"-ffmpeg: permission denied":                                func() error { return clips([]string{"-dir", t.TempDir(), "-ffmpeg", dir}) },
		"-ffmpeg: executable file not found":                        func() error { return clips([]string{"-dir", t.TempDir(), "-ffmpeg", "sekrit"}) },
		"-clips, mpeg2-1080i-ac3: no clock or no keyframes; remove": func() error { _, err := source{dir: &dir}.origin([]startbench.Channel{clip}); return err },
	} {
		if err := does(); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "sekrit") {
			t.Errorf("%v, want it refused for %q", err, want)
		}
	}
}

// printing is what a command writes to standard error, where flag prints, and what it
// returns.
func printing(t *testing.T, command func() error) (string, error) {
	file, err := os.Create(filepath.Join(t.TempDir(), "printed"))
	if err != nil {
		t.Fatal(err)
	}
	defer func(was *os.File) { os.Stderr = was }(os.Stderr)
	os.Stderr = file
	failed := command()
	printed, err := os.ReadFile(file.Name())
	if err := errors.Join(err, file.Close()); err != nil {
		t.Fatal(err)
	}
	return string(printed), failed
}

// asCommand is set where the test binary is started as the program.
const asCommand = "TVSTARTBENCH_AS_COMMAND"

func TestMain(m *testing.M) {
	if os.Getenv(asCommand) != "" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// With nobody left to read what it prints, the program ends by itself, and says so. A
// signal would end it with its login and its sessions left on the server.
func TestOutputThatIsGoneIsAnError(t *testing.T) {
	results := filepath.Join(t.TempDir(), "o.jsonl")
	var body strings.Builder
	if err := errors.Join(startbench.Write(&body, startbench.Start{Channel: "one"}), os.WriteFile(results, []byte(body.String()), 0o600)); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"report", results}, {"compare", results, results}} {
		from, to, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		_ = from.Close()
		cmd := exec.CommandContext(t.Context(), os.Args[0], args...)
		var said strings.Builder
		cmd.Env, cmd.Stdout, cmd.Stderr = append(os.Environ(), asCommand+"=1"), to, &said
		_ = cmd.Run()
		_ = to.Close()
		if cmd.ProcessState.ExitCode() != 1 || !strings.Contains(said.String(), "broken pipe") {
			t.Errorf("%s: %v, said %q", args[0], cmd.ProcessState, said.String())
		}
	}
}

func TestEachSourceHasAnAddressOfItsOwn(t *testing.T) {
	channels := []startbench.Channel{{Format: startbench.Formats[0], Delivery: startbench.Live}, {Format: startbench.Formats[1], Delivery: startbench.Live}}
	for zap, want := range map[bool]int{false: 9, true: 1} {
		all, err := groups("playlist,tuner", "http://bench", channels, 4, zap)
		addresses := map[string]bool{}
		for _, g := range all {
			for _, s := range g.Sources {
				addresses[s.Address] = true
			}
			if len(g.Sources) != want {
				t.Errorf("%s has %d sources, want %d", g.Label, len(g.Sources), want)
			}
		}
		if err != nil || len(all) != 2 || len(addresses) != 2*want {
			t.Errorf("error %v, %d groups at %v", err, len(all), addresses)
		}
	}
}

// runOf is a run of one channel, whose results go to out, on a server that answers so.
func runOf(t *testing.T, format, out string, answer http.HandlerFunc) error {
	t.Setenv("SILO_ADMIN_USER", "admin")
	t.Setenv("SILO_ADMIN_PASSWORD", "sekrit")
	// Three pictures, each with a clock and what a decoder begins with.
	var clip string
	for n := range 3 {
		clip += "\x47\x41\x00\x30\x07\x10\x00\x00" + string(rune(n)) + "\x00\x00\x00\x00\x00\x01\xE0\x00\x00\x80\x00\x00\x00\x00\x01\x67" + strings.Repeat("\xFF", 163)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, format+".ts"), []byte(clip), 0o600); err != nil {
		t.Fatal(err)
	}
	silo := httptest.NewServer(answer)
	defer silo.Close()
	return run([]string{"-server", silo.URL, "-clips", dir, "-formats", format, "-deliveries", "live", "-advertise", "http://bench:5130", "-listen", "127.0.0.1:0",
		"-out", out, "-rounds", "1", "-via", "playlist", "-parts", "no"})
}

// A run that is stopped goes on for a while, and its file can have been cleared away for
// the next by then.
func TestFileOfTheNextRunIsLeft(t *testing.T) {
	out := filepath.Join(t.TempDir(), "o.jsonl")
	for _, next := range []bool{false, true} {
		err := runOf(t, "h264-1080p30-aac", out, func(w http.ResponseWriter, _ *http.Request) {
			if next {
				if err := errors.Join(os.Remove(out), os.WriteFile(out, []byte("next"), 0o600)); err != nil {
					t.Error(err)
				}
			}
			w.WriteHeader(http.StatusForbidden)
		})
		if kept, _ := os.ReadFile(out); err == nil || next != (string(kept) == "next") || next != strings.Contains(err.Error(), "removed or replaced") {
			t.Errorf("next run %t: error %v, kept %q", next, err, kept)
		}
	}
}

// A server that holds the read of a starting session does so for a player that takes no
// parts too.
func TestRunWithoutPartsHasReadsHeld(t *testing.T) {
	format, _ := startbench.FormatOf("h264-1080p30-aac")
	channel := startbench.Channel{Format: format, Delivery: startbench.Live}
	var reads, starts []string
	err := runOf(t, format.Name, filepath.Join(t.TempDir(), "o.jsonl"), func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		state := "ended"
		switch path := strings.TrimPrefix(r.URL.Path, "/api/v2"); {
		case r.Method == http.MethodDelete, path == "/auth/logout":
			w.WriteHeader(http.StatusNoContent)
			return
		case r.Method == http.MethodGet && path == "/admin/tv/sources":
			_, _ = io.WriteString(w, "{}")
			return
		case path == "/tv/channels/1/session":
			state = "starting"
			starts = append(starts, string(body))
		case path == "/tv/sessions/1":
			reads = append(reads, r.URL.RawQuery)
		}
		_, _ = fmt.Fprintf(w, `{"access_token":"t","installation_id":"1","terminal":true,"live_quick_start":true,"id":"1","channel_id":"1","state":%q,"items":[{"id":"1","name":%q}]}`, state, channel.Name())
	})
	if err != nil || len(starts) != 1 || strings.Contains(starts[0], "quick_start") || len(reads) == 0 || reads[0] != "wait_seconds=10" {
		t.Errorf("error %v, started with %q, read with %q; want one start without parts, and its read held", err, starts, reads)
	}
}

func TestStartIsKeptWhenTheOutputIsGone(t *testing.T) {
	_, gone, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = gone.Close()
	defer func(was *os.File) { os.Stdout = was }(os.Stdout)
	os.Stdout = gone
	var results strings.Builder
	if err := keep(&results, startbench.Start{Channel: "one"}); err == nil || !strings.Contains(results.String(), `"one"`) {
		t.Errorf("error %v, kept %q", err, results.String())
	}
}
