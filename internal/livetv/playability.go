package livetv

import (
	"context"
	"time"
)

// UnplayableFor is how long a mark made at open holds before a start tries
// the channel again: a provider may change a stream without changing its
// playlist entry.
const UnplayableFor = 24 * time.Hour

// UnsupportedSource is the one reason a channel is marked with: the server
// read what the channel is and cannot package it (ErrUnsupportedSource).
const UnsupportedSource = "unsupported_source"

// Unplayable is the mark on a channel the server found it cannot play.
type Unplayable struct {
	// Reason is UnsupportedSource.
	Reason string
	// VideoCodec and AudioCodec are what the stream carried, when the probe
	// got that far; they are what the admin page shows as the why.
	VideoCodec, AudioCodec string
	// Since is when the mark was made at open. It is zero for a channel its
	// source's own lineup marks (a tuner's does): such a mark has no age and
	// holds until a refresh says otherwise.
	Since time.Time
}

// Playability records that a channel cannot be played, so that the next
// start answers without connecting to the source. A playlist says nothing of
// a stream's codecs; they are known only once a stream is opened, and
// without a record every start of such a channel, by every viewer, would
// spend one of the account's connections to learn the same thing again.
//
// The life of a mark:
//
//   - Made by the feeder, when Adapter.Open or the probe of what it opened
//     answers ErrUnsupportedSource (SourceStore.MarkUnplayableIf), by the hub,
//     when a packager finds as much later, and by a refresh, for a
//     channel the source's lineup itself marks (LineupChannel.Unsupported;
//     Since stays zero). An answer that may pass (ErrStreamUnreadable) makes
//     none: a source sends a finished clip in a channel's place, or a
//     stream that is broken for a while, and the channel only rests
//     (Hub.Resting).
//   - Read by Sessions.Start, after access is decided and before anything
//     is reserved or dialed (Unplayable): a marked channel answers
//     ErrUnsupportedSource, which the API answers as 422
//     tv_unsupported_source.
//   - Cleared by a stream that opens and plays (SourceStore.ClearUnplayable),
//     and by a refresh for a channel whose
//     entry changed: another address, or other declared codecs. A refresh
//     that finds the entry as it was leaves a mark made at open alone,
//     unless the lineup itself now marks the channel: the source's verdict
//     replaces the one found at open, and has no age.
//   - Cleared for every channel of a source, those the source itself marks
//     excepted, when an administrator asks for its refresh
//     (SourceAdmin.RefreshSource): the next start tries each again. A
//     scheduled refresh does not.
//   - Lapsed after UnplayableFor: Unplayable no longer reports a mark made
//     at open that is older, and the next start opens the stream again,
//     which either plays or marks it afresh.
//
// The channel stays in every lineup, guide and collection: what a viewer
// sees is a channel that answers "this server cannot play it", not one that
// vanished. The admin channel list shows the reason, the codecs and since
// when (SourceChannel.Unsupported, VideoCodec, AudioCodec, UnsupportedAt).
//
// The source part's store implements it beside SourceStore, whose
// MarkUnplayableIf a feed marks through. With no Playability in the build a
// start reads no mark and dials every time.
type Playability interface {
	// MarkUnplayable stores mark on the channel, replacing an earlier one.
	// A channel that does not exist is ErrNotFound.
	MarkUnplayable(ctx context.Context, channelID string, mark Unplayable) error
	// Unplayable reports the channel's mark as of at: ok is false when it
	// has none, and when the one it has was made at open more than
	// UnplayableFor before at.
	Unplayable(ctx context.Context, channelID string, at time.Time) (mark Unplayable, ok bool, err error)
}
