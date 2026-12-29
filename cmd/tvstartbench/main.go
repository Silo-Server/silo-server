// Command tvstartbench measures how long live channels take to start on a
// running server, for the kinds of stream that tuners and playlist sources
// send. internal/livetv/startbench/README.md says how to run it.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv/startbench"
)

func main() {
	commands := map[string]func([]string) error{"clips": clips, "run": run, "serve": serve, "compare": compare, "report": report}
	if len(os.Args) < 2 || commands[os.Args[1]] == nil {
		fmt.Fprint(os.Stderr, `Usage: tvstartbench <command> [flags]

Commands:
  clips    make the clips the bench's source sends
  run      serve the clips as sources, add them to a server and time its starts
  serve    serve the clips only, for a proxy or a browser
  report   print one run's results as a table
  compare  print two runs side by side
`)
		os.Exit(2)
	}
	// A reader of the output that goes away is an error to print to it, and not the end of
	// the program before it let go of what it holds.
	signal.Ignore(syscall.SIGPIPE)
	if err := commands[os.Args[1]](os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "tvstartbench:", err)
		os.Exit(1)
	}
}

func signaled() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// parse reads a command's flags. What is left over is refused: the flags after it
// were not read. An error tells the place of an argument and not what is in it, which
// can be an address with a password or a token: flag's own errors repeat it.
func parse(fs *flag.FlagSet, args []string) error {
	fs.SetOutput(io.Discard)
	err := fs.Parse(args)
	read := len(args) - fs.NArg()
	switch {
	case errors.Is(err, flag.ErrHelp):
		fs.SetOutput(os.Stderr)
		fs.Usage()
		os.Exit(0)
	case err != nil && !strings.HasPrefix(err.Error(), "bad flag syntax"):
		return fmt.Errorf("argument %d after the command: unknown flag, or a missing or invalid value; -h lists the flags", read)
	case fs.NArg() > 0:
		return fmt.Errorf("argument %d after the command is not a flag (no spaces in comma-separated lists)", read+1)
	}
	return nil
}

// unnamed is why a file, an address or a command can't be used, without its name: that
// is what the user typed.
func unnamed(err error) error {
	if no, ok := errors.AsType[syscall.Errno](err); ok {
		return no
	}
	if file, ok := errors.AsType[*os.PathError](err); ok {
		return file.Err
	}
	if address, ok := errors.AsType[*net.AddrError](err); ok {
		return errors.New(address.Err)
	}
	if command, ok := errors.AsType[*exec.Error](err); ok {
		return command.Err
	}
	return errors.New("cannot be used")
}

// listed is what the comma separated list of a flag names, each once.
func listed[T any](flag, list string, of func(string) (T, bool)) ([]T, error) {
	var out []T
	var had []string
	for i, name := range strings.Split(list, ",") {
		if name = strings.TrimSpace(name); slices.Contains(had, name) {
			continue
		}
		named, ok := of(name)
		if !ok {
			return nil, fmt.Errorf("%s, item %d: unknown name", flag, i+1)
		}
		out, had = append(out, named), append(had, name)
	}
	return out, nil
}

// checkAddress refuses what the server would, before it is asked, and gives the
// host. The error is without the address, which can hold a password.
func checkAddress(address string) (string, error) {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return "", errors.New("give an http or https address with a host and no user information")
	}
	return u.Hostname(), nil
}

// checkBase also refuses what can't have a path put after it.
func checkBase(address string) error {
	_, err := checkAddress(address)
	if err == nil && strings.ContainsAny(address, "?#") {
		err = errors.New("must not include a query or fragment")
	}
	return err
}

// checkSource also refuses the hosts that the server takes for no source. A
// name is the server's to look up.
func checkSource(address string) error {
	host, err := checkAddress(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if strings.EqualFold(host, "localhost") || err == nil && !ip.IsGlobalUnicast() {
		return errors.New("the server refuses loopback, link-local, and unspecified addresses: pass an address the server can reach")
	}
	return nil
}

// chosen are the formats a comma separated list names; empty is all.
func chosen(list string) ([]startbench.Format, error) {
	if list == "" {
		return startbench.Formats, nil
	}
	return listed("-formats", list, startbench.FormatOf)
}

func clips(args []string) error {
	fs := flag.NewFlagSet("clips", flag.ContinueOnError)
	dir := fs.String("dir", "", "directory to make the clips in, required; they take about 2 GB")
	ffmpeg := fs.String("ffmpeg", "ffmpeg", "FFmpeg with libx264 and libx265")
	formats := fs.String("formats", "", "formats to make, separated by commas; all when empty")
	jobs := fs.Int("jobs", 4, "clips made at once")
	if err := parse(fs, args); err != nil {
		return err
	}
	list, err := chosen(*formats)
	if err != nil {
		return err
	}
	if *dir == "" {
		return errors.New("-dir is required")
	}
	if err := os.MkdirAll(*dir, 0o750); err != nil {
		return fmt.Errorf("-dir: %w", unnamed(err))
	}
	ctx, stop := signaled()
	defer stop()
	var wg sync.WaitGroup
	slots, failed := make(chan struct{}, max(*jobs, 1)), make(chan error, len(list))
	for _, f := range list {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			if err := startbench.MakeClip(ctx, *ffmpeg, *dir, f); err != nil {
				// These two are of a command that could not be started.
				if errors.As(err, new(*exec.Error)) || errors.As(err, new(*os.PathError)) {
					err = fmt.Errorf("-ffmpeg: %w", unnamed(err))
				}
				failed <- err
				return
			}
			fmt.Println("made", f.Name)
		})
	}
	wg.Wait()
	close(failed)
	var all []error
	for err := range failed {
		all = append(all, err)
	}
	return errors.Join(all...)
}

// source are the flags of the bench's own source.
type source struct {
	dir, listenOn, advertise, formats, deliveries *string
}

func sourceFlags(fs *flag.FlagSet) source {
	return source{
		dir:        fs.String("clips", "", "directory of the clips, required"),
		listenOn:   fs.String("listen", ":5130", "address the source listens on"),
		advertise:  fs.String("advertise", "", "the source's address as the server reaches it, required, such as http://192.168.1.50:5130; the server refuses loopback"),
		formats:    fs.String("formats", "", "formats to send, separated by commas; all when empty"),
		deliveries: fs.String("deliveries", "live,ahead2,ahead10,slow,hls2,hls6", "ways to send them, separated by commas"),
	}
}

// channels are the formats, each sent in every way.
func (s source) channels() ([]startbench.Channel, error) {
	if *s.dir == "" || *s.advertise == "" {
		return nil, errors.New("-clips and -advertise are required")
	}
	if err := checkBase(*s.advertise); err != nil {
		return nil, fmt.Errorf("-advertise: %w", err)
	}
	formats, err := chosen(*s.formats)
	if err != nil {
		return nil, err
	}
	deliveries, err := listed("-deliveries", *s.deliveries, startbench.DeliveryOf)
	if err != nil {
		return nil, err
	}
	var out []startbench.Channel
	for _, f := range formats {
		for _, d := range deliveries {
			out = append(out, startbench.Channel{Format: f, Delivery: d})
		}
	}
	return out, nil
}

// origin loads the clips of the channels, which all have to be there.
func (s source) origin(channels []startbench.Channel) (*startbench.Origin, error) {
	loaded := map[string]*startbench.Clip{}
	for _, ch := range channels {
		if loaded[ch.Format.Name] != nil {
			continue
		}
		clip, err := startbench.LoadClip(*s.dir, ch.Format)
		if err != nil {
			// clips does not make one again that is there.
			mend := "remove this clip and generate it again"
			if errors.Is(err, os.ErrNotExist) {
				mend = "generate the clips first, or select existing ones with -formats"
			}
			return nil, fmt.Errorf("-clips, %s: %w; %s", ch.Format.Name, unnamed(err), mend)
		}
		loaded[ch.Format.Name] = clip
	}
	return startbench.NewOrigin(*s.advertise, channels, loaded), nil
}

// listen serves the source until ctx ends.
func (s source) listen(ctx context.Context, origin *startbench.Origin) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", *s.listenOn)
	if err != nil {
		return fmt.Errorf("-listen: %w", unnamed(err))
	}
	server := &http.Server{Handler: origin, ReadHeaderTimeout: 10 * time.Second}
	context.AfterFunc(ctx, func() { _ = server.Close() })
	go func() { _ = server.Serve(ln) }()
	return nil
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	src := sourceFlags(fs)
	if err := parse(fs, args); err != nil {
		return err
	}
	channels, err := src.channels()
	if err != nil {
		return err
	}
	origin, err := src.origin(channels)
	if err != nil {
		return err
	}
	ctx, stop := signaled()
	defer stop()
	if err := src.listen(ctx, origin); err != nil {
		return err
	}
	fmt.Printf("playlist %s/playlist.m3u\ntuner %s\n", origin.Base, origin.Base+startbench.TunerPath)
	<-ctx.Done()
	return nil
}

// A server takes so many sources unless its tv.max_live_sources is raised, with
// names no longer than this.
const (
	maxSources    = 20
	maxSourceName = 200
)

// gracePeriod is livetv.GracePeriod, whose package can't be built without cgo, and
// minCold is that with time to close the channel. The server dials a source it has just
// closed a channel of only after a moment.
const (
	gracePeriod = 12 * time.Second
	minCold     = gracePeriod + time.Second
)

// maxZapCold is how long a player that zaps may wait for its next channel. It asks for
// nothing in that time, and did not for some seconds before.
const maxZapCold = 30 * time.Second

// sourceName is what -via can call a source. Anything else is not printed: it
// may be an address, with a password in it.
var sourceName = regexp.MustCompile(`^[\w-]+$`)

// groups are the sources that -via names. A server is given an address once
// only, so each of the bench's own has one of its own.
func groups(via, base string, channels []startbench.Channel, lanes int, zap bool) ([]startbench.Group, error) {
	called, tuner, limit := "bench ", startbench.TunerPath, 16
	// A source is left alone after a start, for longer than the start took. With one to
	// use and one to rest for each lane, and one more, a lane hardly ever waits for one.
	own := 2*lanes + 1
	if zap {
		called, tuner, limit, own = "bench zap ", startbench.OneTunerPath, 1, 1
	}
	var out []startbench.Group
	total := 0
	for i, part := range strings.Split(via, ",") {
		name, address, proxied := strings.Cut(strings.TrimSpace(part), "=")
		g := startbench.Group{Label: called + name, Channels: channels}
		s := startbench.Source{Name: g.Label, Kind: "playlist", Address: address, Limit: limit}
		copies := 1
		switch bench := name == "playlist" || name == "tuner"; {
		case bench == proxied, !sourceName.MatchString(name):
			return nil, fmt.Errorf("-via, item %d: give playlist, tuner, or another name of letters, digits, - and _ with =<address>", i+1)
		case name == "playlist":
			copies = own
		case name == "tuner":
			s.Kind, s.Address, copies = "tuner", base+tuner, own
			if g.Channels = startbench.Tuned(channels); len(g.Channels) == 0 {
				return nil, errors.New("a tuner sends live: -via tuner needs live in -deliveries")
			}
		case strings.HasPrefix(address, "tuner:"):
			s.Kind, s.Address = "tuner", strings.TrimPrefix(address, "tuner:")
		}
		flag, given := "-advertise", base
		if proxied {
			flag, given = fmt.Sprintf("-via, item %d", i+1), s.Address
		}
		if err := checkSource(given); err != nil {
			return nil, fmt.Errorf("%s: %w", flag, err)
		}
		if zap && len(g.Channels) < 2 {
			return nil, fmt.Errorf("-via, item %d: -zap switches between channels and needs at least two", i+1)
		}
		for n := range copies {
			if !zap {
				s.Name = fmt.Sprintf("%s %d", g.Label, n+1)
			}
			if len(s.Name) > maxSourceName {
				return nil, fmt.Errorf("-via, item %d: source name is too long (at most %d characters including the benchmark's prefix and number)", i+1, maxSourceName)
			}
			switch {
			case name == "playlist":
				s.Address = base + "/playlist.m3u?for=" + url.QueryEscape(s.Name)
			case name == "tuner" && !zap:
				s.Address = fmt.Sprintf("%s%s/%d", base, tuner, n+1)
			}
			g.Sources = append(g.Sources, s)
		}
		if slices.ContainsFunc(out, func(o startbench.Group) bool {
			return o.Label == g.Label || o.Sources[0].Address == g.Sources[0].Address
		}) {
			return nil, fmt.Errorf("-via, item %d: duplicate name or address", i+1)
		}
		if total += copies; total > maxSources {
			return nil, fmt.Errorf("a server takes %d sources by default, and this takes more: take fewer -lanes", maxSources)
		}
		out = append(out, g)
	}
	return out, nil
}

func run(args []string) (err error) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	src := sourceFlags(fs)
	server := fs.String("server", "", "the server's address, required")
	via := fs.String("via", "playlist,tuner", "sources to start from: playlist and tuner are the bench's own; <name>=<playlist address> or <name>=tuner:<address> is a proxy in front of it")
	rounds := fs.Int("rounds", 5, "starts of each channel")
	watch := fs.Duration("watch", 8*time.Second, "how long to watch each start for stalls, "+startbench.MaxWatch.String()+" at most")
	lanes := fs.Int("lanes", 4, "channels started side by side")
	cold := fs.Duration("cold", minCold, "how long a channel and its source are left alone between two starts; the server keeps a channel nobody watches for 12 s")
	parts := fs.String("parts", "auto", "whether the player takes parts of segments: yes, no, or auto for what the server says it can do")
	zap := fs.Bool("zap", false, "go from channel to channel as one player, on a source of one connection")
	convert := fs.Bool("convert", true, "also start H.265 as a player that does not take it")
	out := fs.String("out", "", "new file for the starts, one JSON object a line, required")
	if err := parse(fs, args); err != nil {
		return err
	}
	// Whatever can be known here is checked before the server hears of it.
	user, password := os.Getenv("SILO_ADMIN_USER"), os.Getenv("SILO_ADMIN_PASSWORD")
	switch {
	case *server == "" || *out == "" || user == "" || password == "":
		return errors.New("-server, -out, SILO_ADMIN_USER and SILO_ADMIN_PASSWORD are required")
	case *rounds < 1 || *lanes < 1 || *watch <= 0:
		return errors.New("-rounds, -lanes and -watch must be greater than 0")
	case *cold < minCold:
		// The bench's own HLS source would begin again under the server that still reads it.
		return fmt.Errorf("-cold must be at least %v: the server keeps an unwatched channel open for %v, and the next start would not be cold", minCold, gracePeriod)
	case *watch > startbench.MaxWatch:
		return fmt.Errorf("-watch takes %v at most: the clips end soon after", startbench.MaxWatch)
	case *zap && *cold > maxZapCold:
		return fmt.Errorf("-zap allows -cold of at most %v: the server ends a session after 45s with no requests, leaving no active channel to switch from", maxZapCold)
	case !slices.Contains([]string{"auto", "yes", "no"}, *parts):
		return errors.New("-parts takes yes, no or auto")
	}
	if err := checkBase(*server); err != nil {
		return fmt.Errorf("-server: %w", err)
	}
	channels, err := src.channels()
	if err != nil {
		return err
	}
	plan := startbench.Plan{Rounds: *rounds, Watch: *watch, Convert: *convert, Lanes: *lanes, Cold: *cold, Parts: *parts == "yes", Zap: *zap}
	if *zap {
		plan.Lanes = 1
	}
	if plan.Groups, err = groups(*via, strings.TrimSuffix(*src.advertise, "/"), channels, *lanes, *zap); err != nil {
		return err
	}
	origin, err := src.origin(channels)
	if err != nil {
		return err
	}
	ctx, stop := signaled()
	defer stop()
	file, err := os.OpenFile(*out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("-out: %w", unnamed(err))
	}
	var all []startbench.Start
	defer func() {
		// Somebody can have given the name to another run while this one ended.
		made, _ := file.Stat()
		there, _ := os.Stat(*out)
		switch {
		case !os.SameFile(made, there):
			err = errors.Join(err, errors.New("-out: the file was removed or replaced during the run"))
		case len(all) == 0:
			_ = os.Remove(*out) // the next run may have the name
		}
		err = errors.Join(err, file.Close())
	}()
	if err := src.listen(ctx, origin); err != nil {
		return err
	}
	silo, err := startbench.SignIn(ctx, *server, user, password)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, silo.SignOut()) }()
	for i := range plan.Groups {
		g := &plan.Groups[i]
		for _, s := range g.Sources {
			lineup, err := silo.AddSource(ctx, s, g.Channels)
			if err != nil {
				return fmt.Errorf("source %q: %w", s.Name, err)
			}
			g.Lineups = append(g.Lineups, lineup)
		}
	}
	// Asked once live TV is on, which adding the sources sees to.
	takes, err := silo.TakesParts(ctx)
	if err != nil {
		return err
	}
	if *parts == "auto" {
		plan.Parts = takes
	}
	err = startbench.Run(ctx, silo, origin, plan, func(s startbench.Start) error {
		all = append(all, s)
		return keep(file, s)
	})
	if _, shown := fmt.Print(startbench.Table(startbench.Summarize(all))); err == nil {
		err = shown
	}
	return err
}

// keep writes a start to the results, and then prints it: the output can be gone.
func keep(results io.Writer, s startbench.Start) error {
	if err := startbench.Write(results, s); err != nil {
		return err
	}
	_, err := fmt.Println(s.Line())
	return err
}

// read is the results in the file that is the nth argument.
func read(args []string, n int) ([]startbench.Start, error) {
	body, err := os.ReadFile(args[n-1]) //nolint:gosec // a results file the operator names
	if err != nil {
		return nil, fmt.Errorf("argument %d after the command: %w", n, unnamed(err))
	}
	return startbench.Read(bytes.NewReader(body))
}

func report(args []string) error {
	if len(args) != 1 {
		return errors.New("report takes one results file")
	}
	starts, err := read(args, 1)
	if err != nil {
		return err
	}
	_, err = fmt.Print(startbench.Table(startbench.Summarize(starts)))
	return err
}

func compare(args []string) error {
	if len(args) != 2 {
		return errors.New("compare takes the results before and after")
	}
	before, err := read(args, 1)
	if err != nil {
		return err
	}
	after, err := read(args, 2)
	if err != nil {
		return err
	}
	_, err = fmt.Print(startbench.Compare(before, after))
	return err
}
