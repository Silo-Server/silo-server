package tv

import (
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
)

// TestAChannelWithNothingUnderALimitIsLeftOutDB: a live channel on which a
// profile with a limit may watch nothing its guide lists is in none of its
// lists, counts, groups or searches. It reads by id, unlisted; its tune
// says a session is refused; and the administrator is told why. It is back
// once the guide lists a program the limit allows.
func TestAChannelWithNothingUnderALimitIsLeftOutDB(t *testing.T) {
	f := newLiveFixture(t, true)
	ctx := t.Context()
	adult := f.addProfile(t, "adult", false)
	limited := restricted(f.addProfile(t, "limited", false), "PG-13", false)
	lenient := restricted(limited, "PG-13", true)
	advised := adult
	advised.MaturityLimits = access.MaturityLimits{MaxAdvisoryAge: 12, RequireAdvisoryAge: true}
	now := time.Now().UTC().Truncate(time.Second)
	add := func(channelID, rating string, from, to time.Duration) {
		t.Helper()
		if _, err := f.repo.CreateProgram(ctx, Program{ChannelID: channelID, StartAt: now.Add(from), EndAt: now.Add(to), Title: "Show", Rating: rating,
			Origin: ProgramOriginXMLTV}); err != nil {
			t.Fatal(err)
		}
	}
	bare, unrated, mature, over := f.addLive(t, "Bare", ""), f.addLive(t, "Unrated", ""), f.addLive(t, "Mature", ""), f.addLive(t, "Over", "")
	later, rated := f.addLive(t, "Later", ""), f.addLive(t, "Rated", "PG")
	add(unrated, "", -time.Hour, time.Hour)
	add(mature, "R", -time.Hour, time.Hour)
	add(over, "G", -2*time.Hour, -time.Hour)
	add(later, "R", -time.Hour, time.Hour)
	add(later, "PG", 30*time.Hour, 31*time.Hour)
	live := []string{bare, unrated, mature, over, later, rated}
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET source_group = name WHERE id = ANY ($1)`, live); err != nil {
		t.Fatal(err)
	}

	listed := func(scope access.Scope, query ChannelQuery) []string {
		t.Helper()
		channels, _, err := f.projector.VisibleChannels(ctx, scope, query)
		if err != nil {
			t.Fatal(err)
		}
		return f.own(channels, live...)
	}
	for _, c := range []struct {
		name  string
		scope access.Scope
		want  []string
	}{
		{"no limit", adult, live},
		{"a rating limit", limited, []string{later, rated}},
		{"a rating limit that allows unrated titles", lenient, []string{bare, unrated, over, rated, later}},
		{"a limit that needs an advisory age", advised, nil},
	} {
		want := slices.Clone(c.want)
		slices.Sort(want)
		if c.name == "a rating limit that allows unrated titles" {
			// It watches the time without a listing on every channel it sees.
			want = slices.Clone(live)
			slices.Sort(want)
		}
		if got := listed(c.scope, ChannelQuery{}); !slices.Equal(got, want) {
			t.Errorf("%s: lists %v, want %v", c.name, got, want)
		}
	}
	if got := listed(limited, ChannelQuery{Search: "mature"}); len(got) != 0 {
		t.Errorf("a search finds the channel left out: %v", got)
	}
	groups, _, err := f.projector.VisibleGroups(ctx, limited)
	if err != nil || !slices.Equal(groupNames(groups), []string{"Later", "Rated"}) {
		t.Errorf("groups %v, %v; want those of the channels listed", groupNames(groups), err)
	}

	for _, c := range []struct {
		channel         string
		listed, refused bool
	}{{bare, false, true}, {mature, false, true}, {later, true, true}, {rated, true, false}} {
		read, err := f.projector.VisibleChannel(ctx, limited, c.channel)
		if err != nil || read.Listed != c.listed {
			t.Errorf("%s by id: listed %v, %v; want %v", read.Name, read.Listed, err, c.listed)
		}
		tune, err := f.projector.CanTune(ctx, limited, c.channel, now)
		_, accessErr := f.access(limited, c.channel)
		if err != nil || tune.Refused != c.refused || (accessErr != nil) != c.refused {
			t.Errorf("%s: a tune says refused %v (%v), a session %v; want refused %v", read.Name, tune.Refused, err, accessErr, c.refused)
		}
	}
	// The explanation reads the limit the profile has stored.
	f.exec(t, `UPDATE user_profiles SET max_content_rating = 'PG-13' WHERE user_id = $1 AND id = $2`, limited.UserID, limited.ProfileID)
	explained, err := f.projector.ExplainAccess(ctx, limited, bare)
	if err != nil || explained.Channel.Visible || explained.Channel.Rules[len(explained.Channel.Rules)-1].Reason != "nothing_rated" {
		t.Errorf("explained as %+v, %v; want nothing_rated", explained.Channel, err)
	}

	_, before, _ := f.projector.VisibleChannels(ctx, limited, ChannelQuery{})
	add(bare, "TV-G", time.Hour, 2*time.Hour)
	f.repo.rated.held.Store(nil) // as after ratedAheadFresh
	if got := listed(limited, ChannelQuery{}); !slices.Contains(got, bare) {
		t.Errorf("with a program the limit allows ahead it lists %v; want %s too", got, bare)
	}
	if _, after, _ := f.projector.VisibleChannels(ctx, limited, ChannelQuery{}); after == before {
		t.Error("the lineup revision did not change with what the profile lists")
	}
}
