package embeddedsub

import (
	"bytes"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

type pgsSet struct {
	at      int64 // seconds
	state   byte
	objects byte
	corrupt bool
}

// pgsFixture is a file with one PGS track, a display set to a cluster.
func pgsFixture(sets []pgsSet) mkvFixture {
	f := mkvFixture{tracks: []fixtureTrack{{number: 1, uid: 1, codec: "S_HDMV/PGS"}}}
	for _, s := range sets {
		pcs := append([]byte{0x16, 0, 11, 0x07, 0x80, 0x04, 0x38, 0x10, 0, 0, s.state, 0, 0, s.objects}, make([]byte, 8*int(s.objects))...)
		pcs[2] += 8 * s.objects
		f.clusters = append(f.clusters, fixtureCluster{ticks: uint64(s.at * 1000), blocks: []fixtureBlock{
			{track: 1, frames: [][]byte{append(pcs, 0x80, 0, 0)}, duration: -1, corrupt: s.corrupt}}})
	}
	return f
}

func packetSeconds(res *Result) []int64 {
	var at []int64
	for _, p := range res.Packets {
		at = append(at, int64(p.PTS/time.Second))
	}
	return at
}

// A PGS window that opens on a display set placing objects an earlier one
// defined must reach back to the set a decoder can start from, within
// MaxPGSLeadIn, or the screen at the window's start can't be drawn (#2459).
func TestReadPacketsPGSWindowStartsAtADecoderReset(t *testing.T) {
	const normal, acquisition, epoch = 0x00, 0x40, 0x80
	type set = pgsSet
	// An epoch at 5 s cleared at 8 s, then one with a screen every 10 s from
	// 100 s to 200 s.
	sign := []set{{at: 5, state: epoch, objects: 1}, {at: 8, state: normal}, {at: 100, state: epoch, objects: 1}}
	for at := int64(110); at <= 200; at += 10 {
		sign = append(sign, set{at: at, state: normal, objects: 1})
	}
	with := func(at int64, change func(*set)) []set {
		sets := slices.Clone(sign)
		change(&sets[slices.IndexFunc(sets, func(s set) bool { return s.at == at })])
		return sets
	}
	for _, tc := range []struct {
		name     string
		sets     []set
		from, to int64
		want     []int64
	}{
		{"the epoch's start", sign, 185, 195, []int64{100, 110, 120, 130, 140, 150, 160, 170, 180, 190}},
		{"an acquisition point after it", with(160, func(s *set) { s.state = acquisition }), 185, 195, []int64{160, 170, 180, 190}},
		{"no lead-in for a clear", sign, 50, 105, []int64{8, 100}},
		{"no lead-in past a damaged set", with(130, func(s *set) { s.corrupt = true }), 185, 195, []int64{180, 190}},
		{"a reset after a damaged set", func() []set {
			sets := with(160, func(s *set) { s.state = acquisition })
			sets[slices.IndexFunc(sets, func(s set) bool { return s.at == 130 })].corrupt = true
			return sets
		}(), 201, 210, []int64{160, 170, 180, 190, 200}},
		{"no lead-in past the bound", []set{{at: 5, state: epoch, objects: 1}, {at: 700, state: normal, objects: 1}}, 710, 720, []int64{700}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, idx := readFixture(t, pgsFixture(tc.sets))
			for _, concurrency := range []int{2, DefaultConcurrency} {
				res, err := ReadPackets(t.Context(), path, idx, 1, time.Duration(tc.from)*time.Second, time.Duration(tc.to)*time.Second, ReadOptions{Concurrency: concurrency})
				if err != nil {
					t.Fatal(err)
				}
				if got := packetSeconds(res); !slices.Equal(got, tc.want) {
					t.Fatalf("window [%d,%d) with %d reads at once holds sets %v, want %v", tc.from, tc.to, concurrency, got, tc.want)
				}
			}
		})
	}
}

// A window with a damaged set of its own gets no lead-in: it would skip that
// set, and the caller reads the track another way.
func TestReadPacketsDamagedPGSWindowGetsNoLeadIn(t *testing.T) {
	path, idx := readFixture(t, pgsFixture([]pgsSet{
		{at: 100, state: 0x80, objects: 1}, {at: 160, objects: 1},
		{at: 170, objects: 1, corrupt: true}, {at: 180, objects: 1}, {at: 190, objects: 1},
	}))
	res, err := ReadPackets(t.Context(), path, idx, 1, 185*time.Second, 195*time.Second, ReadOptions{})
	var damaged *DamagedError
	if !errors.As(err, &damaged) {
		t.Fatalf("err = %v, want a DamagedError", err)
	}
	if got := packetSeconds(res); !slices.Equal(got, []int64{180, 190}) {
		t.Fatalf("window holds sets %v, want only its own at 180 and 190", got)
	}
}

// A lead-in read stalled past PGSLeadInWait must not hold up the window that
// was already read, and keeps the packet-read slot until it ends.
func TestPGSLeadInDoesNotHoldUpTheWindow(t *testing.T) {
	f := pgsFixture([]pgsSet{{at: 100, state: 0x80, objects: 1}, {at: 200, objects: 1}})
	data := f.build()
	_, idx := readFixture(t, f)
	track, ok := idx.Track(1)
	if !ok {
		t.Fatal("fixture has no PGS track")
	}
	synctest.Test(t, func(t *testing.T) {
		const delay = 4 * PGSLeadInWait
		key := packetReadKey{source: cacheKey{path: "/media/pgs.mkv"}, number: 1}
		read := func(early func(*Result, error, time.Duration)) (*Result, error) {
			r := newFileReader(t.Context(), &slowReaderAt{r: bytes.NewReader(data), delay: delay}, DefaultConcurrency)
			return readMatroskaPackets(t.Context(), r, newBudget(0), idx, track, 200*time.Second, 210*time.Second, ReadOptions{early: early}, DefaultConcurrency)
		}
		res, err := runPacketRead(t.Context(), key, read)
		if err != nil {
			t.Fatal(err)
		}
		if got := packetSeconds(res); !slices.Equal(got, []int64{200}) {
			t.Fatalf("window holds sets %v, want only its own at 200", got)
		}
		if _, err := runPacketRead(t.Context(), key, read); !errors.Is(err, ErrReadBusy) {
			t.Fatalf("same window while its lead-in read is stalled: %v, want ErrReadBusy", err)
		}
		time.Sleep(4 * delay) //nolint:forbidigo // Inside a synctest bubble this only advances the fake clock.
		if _, err := runPacketRead(t.Context(), key, read); err != nil {
			t.Fatalf("same window after the stalled read ended: %v", err)
		}
		time.Sleep(4 * delay) //nolint:forbidigo // Lets the second read's workers exit the bubble.
	})
}
