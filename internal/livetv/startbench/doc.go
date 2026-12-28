// Package startbench measures how long a live channel takes from the press to
// its first picture, against a running server.
//
// One process is both ends: the source the server dials (Origin), which sends
// clips made beforehand at the pace of a live channel, and the player that
// starts a session and loads its playlist as hls.js does. So every moment is
// on one clock, and what the server adds can be told from what the source
// takes: a player can show nothing before the source has sent a whole
// keyframe, however fast the server is.
package startbench
