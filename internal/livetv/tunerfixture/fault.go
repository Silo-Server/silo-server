package tunerfixture

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Fault is how one channel misbehaves, on every tune until it changes. Any
// mix may be set; the zero Fault is a channel that behaves.
type Fault struct {
	// StartDelay holds the answer back this long.
	StartDelay time.Duration
	// Status answers the tune with this status and no stream. One of
	// deviceErrors is answered as a device does: 503, with the error in a
	// header of its own.
	Status int
	// DropAfter cuts the connection this long after the stream began.
	DropAfter time.Duration
	// StallAfter stops sending this long after the stream began, with the
	// connection left open.
	StallAfter time.Duration
}

const allTunersInUse = 805

// deviceErrors are a tuner's own errors, which it answers with 503.
var deviceErrors = map[int]string{
	allTunersInUse: "805 All Tuners In Use", 806: "806 Tune Failed", 807: "807 No Video Data", 811: "811 Content Protection Required",
}

func refuseTune(w http.ResponseWriter, says string) {
	w.Header().Set("X-HDHomeRun-Error", says)
	http.Error(w, says, http.StatusServiceUnavailable)
}

// ParseFault reads a fault: comma-separated parts slow:<duration>,
// status:<code>, drop:<duration> and stall:<duration>. Empty is no fault.
func ParseFault(spec string) (Fault, error) {
	var f Fault
	for part := range strings.SplitSeq(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		kind, value, ok := strings.Cut(part, ":")
		if !ok {
			return Fault{}, fmt.Errorf("fault %q: want kind:value", part)
		}
		if kind == "status" {
			code, err := strconv.Atoi(value)
			if err != nil || deviceErrors[code] == "" && (code < 400 || code > 599 || http.StatusText(code) == "") {
				return Fault{}, fmt.Errorf("fault %q: want an error status, 400 to 599, or a tuner's error, 805, 806, 807 or 811", part)
			}
			f.Status = code
			continue
		}
		d, err := time.ParseDuration(value)
		if err != nil || d <= 0 {
			return Fault{}, fmt.Errorf("fault %q: want a positive duration such as 20s", part)
		}
		switch kind {
		case "slow":
			f.StartDelay = d
		case "drop":
			f.DropAfter = d
		case "stall":
			f.StallAfter = d
		default:
			return Fault{}, fmt.Errorf("fault %q: kinds are slow, status, drop and stall", part)
		}
	}
	return f, nil
}

// ParseChannelFault reads <channel>=<fault>, the program's -fault flag.
func ParseChannelFault(arg string) (int, Fault, error) {
	index, spec, ok := strings.Cut(arg, "=")
	n, err := strconv.Atoi(strings.TrimSpace(index))
	if !ok || err != nil || n < 1 {
		return 0, Fault{}, fmt.Errorf("fault %q: want <channel>=<fault>, such as 3=drop:20s", arg)
	}
	f, err := ParseFault(spec)
	return n, f, err
}

// String is the fault as ParseFault reads it.
func (f Fault) String() string {
	var parts []string
	if f.StartDelay > 0 {
		parts = append(parts, "slow:"+f.StartDelay.String())
	}
	if f.Status != 0 {
		parts = append(parts, "status:"+strconv.Itoa(f.Status))
	}
	if f.DropAfter > 0 {
		parts = append(parts, "drop:"+f.DropAfter.String())
	}
	if f.StallAfter > 0 {
		parts = append(parts, "stall:"+f.StallAfter.String())
	}
	return strings.Join(parts, ",")
}
