// Package tunerfixture is a development and test stand-in for the two kinds
// of live source the server reads: a network tuner and a playlist source with
// its guide file. One Server answers both at once on one listener.
//
// As a tuner it answers the device documents the tuner adapter reads
// (discover.json, lineup.json, lineup_status.json), serves each channel at
// /auto/v<number> as a continuous transport stream, refuses a tune past its
// tuner count with 503 as a device does, and answers the UDP discovery
// request (ServeDiscovery).
//
// As a playlist source it serves a synthetic playlist at /playlist and a
// guide file at /guide, shaped like real ones: guide ids two channels share,
// channels with none, a stream listed twice, entries the server must reject,
// credentials in the stream paths and the address shapes the stream id rule
// is pinned against. Every stream address points back at the fixture.
//
// A channel's stream is made on demand by one encoder that every reader of
// the channel shares (Source; FFmpegSource in the program), started by the
// first reader and stopped when the last leaves, so a lineup of hundreds of
// channels costs nothing until one is tuned. Faults make one channel answer
// an error status, start slowly, drop its stream or stall it; the control
// routes under /fixture/ change them while the fixture runs.
//
// Everything it serves is invented. It holds no address, name or title of a
// real source.
package tunerfixture
