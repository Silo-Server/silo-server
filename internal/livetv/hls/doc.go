// Package hls packages a live channel's transport stream as HLS: the
// Planner, the Packager and its renditions, and the Scratch they write into
// (docs/architecture/tv-live-contract.md, "Ingest and packaging").
//
// # A rendition
//
// A rendition is a row of epochs, each one media playlist and its timeline.
// What writes an epoch is a run of FFmpeg: one process, started under
// procgroup so that ending it ends every process it started, reading the
// ring on standard input. The input is pipe:0 with a protocol whitelist
// of pipe alone. Numeric PIDs select the program's video and audio. All
// output paths are in the run's directory. Of what FFmpeg writes to
// standard error, only messages of known shapes (fixed text with numbers)
// are logged; every other line is counted, since it may quote what a stream
// carries.
//
// FFmpeg writes one transport stream to its standard output, and the packager
// cuts it into segments (cutter.go), where FFmpeg's own HLS writer would. That
// writer keeps a segment to itself until it is whole. The cutter has it on
// disk as it comes, and notes parts of it for the players that begin on those
// (quick.go). A copy of H.265 is fragmented MP4 instead (below), in segments
// and a short playlist of FFmpeg's own, which the packager reads twenty times
// a second. The packager takes each finished segment into its index, and
// serves playlists from the index, cut to each session's window and never
// shorter than the newest 24 seconds. A segment that leaves the playlist stays
// fetchable for three target durations, for a player that still holds a
// playlist listing it. A segment name is served only when the index has it,
// and is opened through an os.Root of the directory of the run that wrote it.
//
// A source that sends in bursts leaves a player that sits close to live with
// nothing between two of them. The packager measures the longest gap and its
// playlists say how far back to start (arrivals.go). It dates segments by
// when they came, for a session's window (settleDates); the playlists carry
// no dates (renderPlaylist).
//
// A playlist's target duration is what its segments are: a player starts three
// target durations from the end of a live playlist, so a target with room to
// spare is distance from live. A transcode forces a keyframe every two seconds
// and cuts every segment there, and declares two seconds. A copy is cut at the
// stream's own keyframes, at the first after each multiple of two seconds: with
// keyframes at least two seconds apart each segment is one gap between them,
// and otherwise shorter than two seconds plus the widest gap. Its epoch learns
// its target when its first segment is done, before any playlist of whole
// segments is served: that segment's length rounded up, two seconds at least,
// which holds every later segment of evenly spaced keyframes; and room for the
// widest gap when the latest 32 gaps the packager has timed (from the video's
// presentation times, as it passes) are uneven. Gaps timed until the rendition
// is ready count too, and until a player was told it, a longer segment raises
// it (roomier). After that, one ends the epoch, and the next declares the cap,
// room for any gap a copy can hold, so keyframes that vary cost one epoch;
// later epochs learn again, so one wide gap does not hold every later target
// up. A copy's target is capped at six seconds until longer segments have been
// validated across clients. A copy that needs more once (a splice) gets a new
// epoch at six. One that needs more again within ten minutes, a source whose
// keyframes are that far apart, ends with ErrStreamChanged and is planned again
// as a transcode, which cuts every two seconds. A first epoch that measured a
// gap between keyframes past six seconds is given up at once. A playlist's
// target duration never changes, as the HLS specification requires (RFC 8216,
// 6.2.1), and the live edge of an epoch with a long target is four targets, so
// the playlist still holds three when its oldest segment leaves (6.2.2). The
// rendition is ready, and its sessions told to play, at livetv.ReadySegments
// segments; for a player that takes parts, at the first part
// (livetv.QuickRendition).
//
// A new run starts, with a new directory, when:
//
//   - the ring lapped the reader (a new reader starts at the newest program
//     map and keyframe);
//   - the program clock jumped (ahead by more than a second or back by more
//     than half of one; streams send a sample at least every 100 ms by the
//     standard, and every 0.7 s at the sparsest seen) or was flagged
//     discontinuous, as when the feed
//     redialed or the playout restarted, and the epoch does not ride through
//     it (below). The next epoch starts at that packet, with the latest
//     current tables in front of it;
//   - a copied segment was longer than the epoch's target duration;
//   - packets of a copied picture are missing and could not be mended (mender, takeLoss);
//   - FFmpeg exited, or ran on flowing input without finishing a segment
//     for 20 seconds. The clock runs only while input arrives, so a pause of
//     the upstream is not a stall.
//
// The run goes on with the epoch before it, after a discontinuity in the
// same playlist, when its first segment has the same codecs and picture size
// and fits the epoch's target duration (goesOn), which then stands, whatever
// the run would learn by itself. A viewer keeps the rewind window and the
// place in it. Any other run begins a new epoch, numbered on from the one
// before, and the one before is retired: its
// playlists and segments answer livetv.ErrEpochRetired. A run's directory
// goes once the run is over and none of its segments is served, which for a
// long window can be an hour after a drop.
//
// Below, what is said of an epoch that ends, starts or rides through a jump
// is said of its run.
//
// A transcode's epoch rides through a jump FFmpeg rebases itself, back, or
// ahead by more than twelve seconds (it is given a threshold of ten, against
// packet times, which the clock leads): its output runs on as one timeline of
// two-second segments, audio and video both. It rides through a discontinuity
// flag over a clock that did not move, too. Nothing else is ridden through: a
// smaller jump ahead would leave a hole; a copy's segment over a splice is as
// long as the keyframe gap across it; and under a flag a copied stream's
// parameters may change. The packet at
// the discontinuity is read whole first, so a change it carries ends the
// epoch as it would anywhere. Ride-throughs are bounded: six in two
// minutes, then discontinuities start epochs and count against the restart
// budget, so a source that never settles still ends. A segment is dated
// from the start of its run plus the lengths before it, so the silence
// before a ridden-through jump puts later dates behind the wall clock; past
// ten seconds of it, the discontinuity starts a new run, dated afresh. Jumps ridden through are logged once a minute at
// most, with how far the clock moved. Only a silence longer than two
// seconds counts, once a block, not the ordinary wait between the blocks of
// a slow stream.
//
// A rendition planned again on the same ingest numbers its epochs on from
// the last one served before it, so a player holding an older epoch's
// address is told it is retired, never given another timeline under the
// same number.
//
// What the run before wrote stays served until its successor has a segment,
// so a player sees a short pause and then a discontinuity, or a retired
// epoch, for which it reloads the master. Restarts of nearly every kind count
// (epochCause): more than eight in two minutes, with a growing wait before each
// after the second, end the rendition with livetv.ErrPackagerFailed. A hardware
// encoder that fails before its first segment is replaced by the software
// encoder for the rest of the rendition, and its device is given back at once,
// unless its input had no pictures. That channel is then encoded in software for
// ten minutes. Any other tries the hardware, for the fault may be the channel's.
// Once the hardware has failed on two channels and made no segment since, every
// channel is encoded in software for ten minutes, so a wedged GPU costs two
// starts and not every start. A failure no longer counts when the software
// encoder makes nothing of that channel either.
//
// FFmpeg never gets a path it could be redirected through. On Linux its
// output directory is the epoch directory itself, opened through the
// scratch's os.Root and inherited as descriptor 3, named /proc/self/fd/3.
// Elsewhere, and where /proc is not mounted, it is the path, checked to be
// the directory the scratch made just before FFmpeg starts.
//
// The rendition lives as long as the context it was started with, or until
// Stop or Packager.Close. Each ends the process group, waits for it, and
// removes the rendition's directory before Done is closed; Close stops
// every rendition at once, and a stopped rendition starts no epoch again.
//
// # Hostile input
//
//   - Not a transport stream: 64 packets in a row without a sync byte, or
//     16 MiB without a program map, end the rendition with
//     ErrPackagerFailed. So does a current program map without video. Either
//     may pass, so the channel rests and is not marked unplayable.
//   - AC-4, at the start or later, including behind a DVB private stream
//     type: ErrUnsupportedSource.
//   - A change of the selected program, PIDs or codecs sends the current
//     stream facts to the hub. The next plan starts from a keyframe under
//     the new map. Tables announcing future changes are ignored.
//   - A transcode scales to the planned size. When the probe misses the
//     size, FFmpeg fits the decoded picture within 1920 by 1080. A change to
//     the size of copied video triggers a new plan. The master uses the
//     dimensions from the first output segment of the current epoch.
//   - Interlaced video is transcoded and deinterlaced (bwdif on the frames
//     flagged interlaced).
//   - Copied H.264 is read as it passes: video whose sequence parameter set
//     allows fields, is not 8-bit 4:2:0, or whose random access points are
//     not IDR pictures (open groups of pictures) cannot be copied. The
//     rendition ends with ErrStreamChanged and the planner remembers the
//     stream, so that the plan the hub makes again is a transcode.
//   - The common output's audio is always made anew, which fills the holes a
//     source leaves in it: a segment without audio stops hls.js for good.
//   - A program without audio plays silently. A track appearing or
//     disappearing changes the plan.
//   - Several audio tracks: the first one the program map lists is the
//     rendition's; the others are dropped, and their changes ignored.
//
// # A copy of H.265
//
// Players take H.265 in fragmented MP4 only, so a run of such a copy writes an
// init file beside its segments, tagged hvc1. The playlist names each run's
// init file before its first segment, and it is served as long as one of
// them is. The master takes the codec string from the parameter sets in it
// (fmp4.go), with the picture size, the frame rate and the range: SDR, PQ or
// HLG.
//
// FFmpeg needs the parameter sets before it writes anything, so a run's
// input is held back until a picture a player can begin at that carries
// them (keygate.go). Broadcast H.265 mostly has open groups of pictures: the
// first pictures shown after such a keyframe need pictures before it, which
// the first segment of a run does not have. They are dropped there, and behind
// a drop from the second group too, since Chrome can lose the first
// (appendHEVCCopy).
//
// The picture and the sound are served as two tracks with a playlist each,
// of the same segments (tracks.go): in one file they stop Chrome for good
// after a rewind. FFmpeg writes both into one file all the same, and holes a
// source leaves in the sound are filled with silence (silence.go). Each segment
// begins exactly where the one before it ended (servedTracks).
//
// The watch over a copy is the same as for H.264, but new parameter sets begin
// a new run, with an init file that has them. More than three times in two
// minutes ends the copy with ErrStreamChanged.
//
// # Captions
//
// CEA-608 and CEA-708 captions stay in band. A copy keeps them in the video
// as it is; a transcode carries them from the decoder to the encoder as
// frame side data. The probe and packager read CEA-608 commands and
// CEA-708 service blocks. The inventory and master list the services seen
// so far. Before any appear, the master lets clients discover later cues.
//
// # Scratch
//
// Segments live under <root>/i-<instance>/<ingest>/<rendition>/<epoch>/.
// The root is SILO_LIVETV_SCRATCH_DIR or .livetv under the executor's
// transcode directory. Library cleanup skips this tree. The executor
// creates the directory for its own use,
// so a root that cannot be written stops live channels then rather than
// failing every viewer. It must be the server user's alone (not a symbolic
// link, not another user's, not writable by its group or others: the default
// sits in the shared temp directory), and must carry a marker file: a root
// that is not empty and has no marker is refused. Every directory under it
// is made owner-only. Every directory the scratch makes
// and every tree it deletes goes through an os.Root of its instance
// directory, so nothing follows a link out. Each process makes its
// instance directory under a temporary name, takes the lock in it, and only
// then gives it its instance name; it holds the lock while it lives, and
// wipes at start only the instance directories whose lock is free, and
// temporary ones a minute old whose lock is free. A second server or the next
// container of a rolling restart sharing the root keeps its segments, and a
// closed scratch makes no new instance.
//
// The sweeper runs every four seconds while anything is held: it removes
// the directories nothing is served from, and while the root holds more than tv.scratch_max_bytes,
// or the disk under it has less than 256 MiB free, it cuts the oldest
// renditions' windows down to the live edge and then ends the newest
// renditions with livetv.ErrScratchFull. One sweep runs at a time, and a
// rendition being ended is neither ended again nor counted against the
// others. Segments cut or pruned from a playlist stay on disk for three
// target durations, for players that still hold a playlist listing them;
// while the disk has less than 256 MiB free they are deleted at once
// instead, since until then they are not room. Below three quarters of the
// budget, a window that was cut is given back.
package hls
