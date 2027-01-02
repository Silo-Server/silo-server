# Intro detection

The daily "Detect markers on this server" task finds intros and end credits in
episodes of series and mixed libraries with marker detection enabled, then end
credits in movies of movie and mixed libraries with it enabled. Code lives in
`internal/intromarkers`; its ffmpeg runs, capability check, and concurrency
limit come from `internal/mediasample` (see [media sampling](media-sampling.md)).
Credits detection is described [below](#credits), and movies
[after it](#movie-credits).

`markers.detect_intros` and `markers.detect_credits` (both default `true`)
choose the kinds, and are read at the start of each run, playback analysis,
and admin request. With intros off, the task skips intro chapters, intro
season groups, and the chapter silence backfill. With credits off, it skips
credits chapters, credits season groups, and movies. Playback analyzes only
the missing kinds that are on and skips files with none left. v2
`redetect-markers` and `refresh-markers` narrow their kinds the same way;
`redetect-markers` answers `409` when none of the requested kinds are on, and
`refresh-markers` does too in `local` mode; in `both` mode the online refresh
still runs. v2 `redetect-intro` predates the settings and ignores them. Turning a kind off never deletes its markers.

Every API server runs the task manager, so the task takes a PostgreSQL
advisory lock before it analyzes anything. While one server holds it, a run on
another server succeeds without analyzing and records `skipped` in its result
data. The admin UI does not show that result data yet, so a skipped run
appears there as a completed run. A server whose ffmpeg cannot compute
Chromaprint fingerprints runs its chapter-only episode pass without the lock,
so it never makes a server that can compare season groups skip. It then tries
the lock for the movie pass, which needs no Chromaprint: if it gets the lock
it analyzes movies under it, and if another server holds it, it skips the
movies, which the lock holder analyzes. A single server without Chromaprint
therefore still analyzes movies. With credits off it has no movie pass, so it
stops after the episodes without trying the lock. If ffmpeg's capability listing itself fails,
the task keeps the lock for the whole run. Analysis started from playback or
for a single item does not take the lock.

## Pipeline

1. **Chapters.** A file whose chapters include one titled like an intro or
   opening takes that chapter as its intro (`chapter:v1`). A silence found
   shortly after the chapter end may extend it (`chapter:silence:v2`); the
   extension is capped at five seconds because longer ones mostly overshot into
   the episode. Other files of the same episode with a matching duration copy
   the result (`episode-version-copy:v1`), except when a named recap precedes
   the intro. Two files can have identical runtimes even when one kept
   chapter times from a cut with a recap.

   Intro and credits detection trim each title, read typographic dashes as
   hyphens and strip a leading chapter number and its separator. For example,
   `03 - OP`, `3–OP` and `3. OP` all count as `OP`. The tags `OP` and `ED`
   must be uppercase.

   A title is intro-like when it holds the word `Intro` or `Introduction`,
   is `OP` in upper case after any chapter number, alone or followed by a
   number or by a space, colon or hyphen and more text (`OP`, `OP2`,
   `OP: <song>`, `3. OP`), or names the opening, with typographic dashes read
   as hyphens: `Opening` followed by what plays (`Opening Credits`,
   `Opening & Credits`, `Opening Titles`, `Opening Theme`, `Opening Sequence`,
   `Opening Song`, `Opening Video`) anywhere in the title except right after a
   letter, digit or dash; after any chapter number, `Opening` alone or followed
   by a number, a dash with a space on either side, a spaced straight quote, or
   a colon, bracket, quote, tilde, slash or bar that starts a song title
   (`7. Opening`, `Opening: <song>`, `Opening — <song>`, `Opening- <song>`,
   `Opening (<song>)`, `Opening ‘<song>’`, `Opening 「<song>」`); or `Opening`
   after a colon or spaced dash at the end (`<show>: Opening`). Scene titles use the word in other senses
   (`… opening night`, `… opening statement`, `Pre-Opening …`,
   `Grand Re-Opening`, `Opening! …`), and such a chapter is not the intro. A
   title holding the word `opening` in any sense is not end credits either.

   Many anime releases title the cold open `Intro` and the opening song `OP`.
   So when any file of the season group (below), the file itself included,
   has an opening song chapter (`OP`, `OP2`, `OP: …`, `Opening`, `Opening 2`,
   `Opening: …`, `Opening - …` or `Opening- …`, each also after a chapter
   number as in `3. OP` or `3. Opening`, but not `Opening Credits`,
   `Opening-Night` or `Opening (…)`), an `Intro` or `Introduction` chapter
   there is read as a cold open and is not the intro.
   This list is narrower than the intro titles above because one such chapter
   changes the intro of every file in the season group. A release that
   never names an opening song keeps `Intro` as its intro. Two adjacent
   intro-like chapters, such as `Intro` then `OP`, are still ambiguous and go
   to Chromaprint. Every pass that reads chapters, including playback, admin
   re-detection, and the silence backfill, reads them against the whole season
   group, so a file's result does not depend on how its analysis started.

   When a file's chapters no longer produce the chapter intro stored for it,
   because they give no intro or one that starts elsewhere (more than half a
   second away), as after a change to these rules or a remux, local analysis
   withdraws it (`chapter:v1`, `chapter:silence:v1`, `chapter:silence:v2`) and
   places the new one if there is one. Starts are compared rather than ranges
   because silence refinement moves only a chapter intro's end, which can reach
   into the next chapter. It withdraws a version copy (`episode-version-copy:v1`)
   once no version of the episode it could be copied from (a duration within
   three seconds) produces an intro with its start, and copies again from a
   version that placed or kept its chapter intro in that run. To publish
   a copy, the writer locks both files in ID order and verifies that the
   source still holds the selected chapter marker and both chapter lists
   still agree with the scan. A chapter after a recap cannot supply or
   preserve a copy. The detector compares the file's season group again
   even when its stored analysis still stands.
   The silence backfill runs after the nightly episode pass and leaves
   withdrawals to that pass, which can compare the whole group.
2. **Chromaprint with silence edges** (`chromaprint:v5`). Remaining files are
   grouped by library, season, and presentation (edition and audio language).
   A file whose audio has no language joins the language most episodes of its
   season and edition have, or the first by name on a tie. Only when no file
   has a language do the untagged files form a group of their own. An untagged
   dub with its own theme still matches only its own episodes, but counts in
   the group's usual intro duration.
   One ffmpeg pass over each file's opening audio (25 percent of the runtime,
   at most ten minutes, with the [late chapter exception](#recap-offsets))
   computes a Chromaprint fingerprint and runs
   `silencedetect` (-50 dB, at least 0.3 seconds) on the stereo downmix. Both
   are cached together. A 5.1 track measured on its own channels is silent
   only while all six are, which reports a fraction of the downmix's silences.
   Each file is compared with the next eight episodes in episode order, and a
   file they leave without a confirmed match of 20 seconds or more with up to
   48 more.

   - **Pair matching.** Point timestamps use libchromaprint's exact spacing
     (1365/11025 seconds). Each candidate alignment between two files is
     refined to a single point, and every shared run at that alignment is
     kept, not only the longest. A run that is mostly silence is dropped. A
     run is split at silences of 0.45 seconds or more, which separates a
     studio logo, or the audio after the intro, from the theme. A run that
     starts after a cold open keeps a pause in its first 15 seconds when what
     follows the pause is long enough to be a match on its own, and a split
     that would leave no piece of 10 seconds is not made.
   - **Consensus.** A file's pair results that agree within 4 seconds on both
     edges form a cluster, each partner episode counting once. The cluster
     the most partners confirm wins, except that a theme two partners confirm
     beats a short logo at the head of the file. The intro is the median of
     the winning cluster.
   - **Edges.** The file's own silences then trim the result. After a cold
     open, a silence of 0.8 to 3 seconds that ends within 8 seconds of the
     start moves the start to its end. The first silence that begins within
     15 seconds before the end moves the end to its start. Neither trim
     leaves less than 9.5 seconds. When the file has chapters, each edge
     then moves onto the nearest chapter start or end within 5 seconds,
     whatever the chapter is titled. A start at zero stays, and a move that
     would leave less than 5 seconds or break the bounds below is dropped.
   - **Bounds.** A match lasts 8 seconds to 3 minutes. One shorter than 20
     seconds needs two partner episodes, and one shorter than 9.5 seconds
     also needs a clean pair score.

   A fingerprint cached before silences were stored is still used. Its file
   is matched the same way without the silence steps, and the opening is not
   read again. The exception is a file whose
   [chapter is in question](#openings-read-again).
3. **Anchor transfer** (`chromaprint:anchor:v5`). An anchor is a file of the
   season group whose intro bounds are already known: a file in the
   comparison whose own chapters mark an intro, taken at the chapter's bounds
   before any silence extension, or a file whose intro a person set. The
   fingerprint points that cover an anchor's intro are searched for in every
   other file with the pair matcher, and where they are found the anchor's
   bounds move by that alignment. The result carries the edges the chapter's
   author or the person chose, where step 2 can only report the audio two
   files share, which often runs past the intro on either side.

   - A transfer counts when at least 40 percent of the anchor's intro matches
     the file at one alignment and the moved bounds last 8 seconds to 3
     minutes. The alignment is the one whose matching runs add up to the
     most, so an intro that matches in parts is not lost to one longer run
     elsewhere.
   - A chapter is no anchor when step 2 found, in the same file, an intro
     that is the chapter moved as a whole: both edges off the same way by
     more than 5 seconds and by amounts within 4 seconds of each other. The
     season's shared audio then has the chapter's length but lies elsewhere,
     as when a release carries chapters authored for another cut. A manual
     anchor is exempt from this check.
   - For a chapter without a named recap, the detector can also correct that
     file's own intro. The direct match from step 2 must score 0.90, the
     sample must cover both ranges, and the comparison must cover the whole
     group. Each file with a copied chapter needs its own match. A correction
     on one version never clears the intro on another. Chapters after a named
     recap use the [recap check](#recap-offsets).
   - Each file tries anchors nearest first in episode order, up to 16 files,
     and stops at five anchor episodes that match. An episode with several
     versions counts once, by the version that matched best. Placements
     within 4 seconds of one another on both edges agree. The place the most
     anchor episodes agree on wins, the nearest anchor's on a tie, and the
     intro is the median of those placements, so anchors that disagree are
     never averaged into a range none of them gave.
   - Each edge then moves onto the nearest chapter boundary of its own file
     within 2 seconds, so a release with untitled chapters at the intro's
     edges keeps them.
   - A transfer normally replaces the step 2 result for its file. A direct
     match that corrects a displaced chapter (`chromaprint:displaced:v5`)
     or a copy (`chromaprint:displaced-copy:v5`) takes precedence. A later
     transfer or a refresh without audio cannot restore the rejected timing.
     That chapter also stays out of the anchor list on later comparisons. A new
     probe can still supply a chapter outside the sample or one that agrees with
     the music.
   - A manually marked file is held out of the comparison and is never
     written, but its fingerprint is read so it can anchor the others, and a
     season with a single unmarked episode is analyzed when another episode
     has a manual intro. A manual clear has no bounds and anchors nothing. A
     save stored as `manual:withheld:v1` is not an anchor either: its bounds
     repeat a provider's marker, and intros placed from it would carry that
     provider's data to episodes where [contribution](#contribution) no
     longer withholds it. Provider markers are not anchors for the same
     reason, and because they describe other copies of the episode. A
     provider answer can cause the file's audio to be checked again
     [when the timing is ambiguous](#chapters-and-online-markers).
   - The group's input signature includes its manual anchors' files and
     bounds, so the next run analyzes the season again after a person sets,
     moves, or clears one. It also includes a digest of its files' chapter
     titles and bounds. The digest uses normalized titles so that a newly
     recognized opening can place intros on other episodes even when the
     season already had an opening. A save does not start that analysis itself. An
     intro an anchor placed is withdrawn when that analysis has every
     fingerprint and places none on the file, even in a group with held-out
     files: manual anchors are read each time, so a held-out file cannot be
     what placed it. The exception is a group where a held-out file that is
     no manual anchor has chapters, such as a chapter file a provider has
     since marked. Its chapter is not read and may be what placed the
     intro, so that group withdraws nothing.

   In replay over seasons kept out of tuning, with chapters hidden and the
   chapter of one random episode per season revealed as the anchor, both
   edges fell within 2 seconds of the authored chapter on 78 percent of the
   other episodes, against 57 percent for step 2 alone, and 8.5 percent were
   in the wrong place, started more than 5 seconds early, or ended more than
   5 seconds late, against 20 percent. With three anchor episodes those were
   82 and 7 percent. The replay had no stored silences, so step 2 ran
   without its silence steps, and with chapters hidden it did not exercise
   the move onto chapter boundaries. It scores against authored chapters, so
   it cannot show an anchor chapter that is itself wrong.

Earlier versions moved a Chromaprint start past subtitle cues in its first
15 seconds (`chromaprint:dialogue:v4`). Most such cues belonged to the opening
itself: song lyrics, often in a translated or karaoke subtitle, title-sequence
narration, or caption credits. The start moved a median 13 to 15 seconds later
and agreed with TheIntroDB and Plex markers far less often. Moving it only past
cues that overlap the start, or begin within half a second after it, still
agreed with TheIntroDB less often than the unrefined start, so
`chromaprint:v4` no longer uses subtitles, and re-analysis replaces
`chromaprint:dialogue:v4` markers under the same-version rule in
`markers.CanWriteMarkerUpdate`.

A season comparison that no longer finds an intro for a file withdraws the
Chromaprint intro an earlier comparison stored for it (any `chromaprint:`
identifier), as after a stricter matching rule or a change to the season's
files. If the file has a usable intro chapter without a preceding recap,
the scanner restores it even if it falls outside the audio sample.
One exception applies when an earlier direct match disproved that chapter.
Losing a comparison partner does not validate the rejected timing. While
the chapter still meets the displacement and window checks, the scanner
keeps the verified audio marker and excludes the chapter from anchor
transfers and version copies. Another episode's `Opening` can change
the selection between `Intro` and `Opening Credits`. For a verified
correction the scanner checks both readings of the file's chapters.
Adding or removing that episode cannot make a rejected chapter usable
again. The scanner checks later matches against the chapter's duration.

A file that rejected a copy may have no intro chapter of its own. It
keeps its verified timing when the match disappears, even if the source
version leaves the library. Clearing the marker would allow a later scan
to copy the rejected timing again. A fresh probe can still supply a
usable chapter, and a qualifying direct match can revise the timing.
Changing the file identity clears either kind of correction.

<a id="openings-read-again"></a>A fingerprint cached before silences were
stored cannot correct a chapter or revise a correction. Without the silence
between them, a studio logo and the theme are one match, which starts and
ends too early and can look like a displaced chapter that in fact fits
(#6299). When such a match would replace a chapter, the scanner first reads
the openings of the group's older fingerprints again, stores them with their
silences and repeats the comparison. It reads the whole group because a theme
split off its logo is shorter than its partners' unsplit matches and would
score 0.65 beside them, not 0.90. A group that already mixes the two kinds,
as when new episodes join it, is therefore read again from 0.65 up. Groups
with no chapter in question are not read.

Every requested old opening needs a fingerprint with a completed silence
pass before the scheduled analyzer changes a chapter. If a reread fails,
lacks an audio codec in its probe, or returns `no_stream`, the chapter
stays as it is and the season group remains partial. Successful rereads
stay cached. Seven-day retries read only the remaining old openings until
every requested opening has a silence pass, even when refreshed files
already fit the chapter. A blocked forced reread on an already settled
season does not schedule its own retry, so an admin re-detects the
affected episode once it is readable.

A correction already stored is checked the same way the next time its group
is analyzed. When the match then starts within 5 seconds of the chapter the
correction rejected, the chapter fits, and the scanner restores it, whether
or not the match is also as long as the chapter. Another chapter that became
the file's intro since, as when a peer's `Opening` leaves, is not restored.

The marker does not record which chapter it rejected. When `Intro` and
`Opening Credits` both lie in the audio sample and are both displaced from
the stored timing, either may be the one, so the scanner restores neither.
A chapter past the sample was never compared. A later match revises that
timing only if it is displaced from both as well, because a match can snap
onto one of the two chapters and place it that way.

Both fallback and correction replace the observed scanner marker in one
transaction. Under a row lock the writer checks the
file identity, the previous marker and the chapter titles and bounds in
order. The chapter pass and later audio comparisons also check those
inputs before revising a correction. A new probe can change the chapters
even when the file identity stays the same. Thumbnail updates do not
affect this check.
A failed replacement leaves the old marker available for playback until
the next attempt. Without a fallback, the writer checks the same chapter
evidence before withdrawing the scanner result. If a probe has added an
opening, the next scan can restore it without a gap in playback markers.

A failed or deferred fingerprint prevents withdrawal. A file held out
because of a manual or online marker could also confirm the old match,
so the scanner usually waits for a complete comparison. The exception
is a stale anchor transfer. If all possible anchors were available and
none placed the intro, the scanner can replace the transfer with the
file's own usable chapter or clear it if there is none.

A group with a held-out file stores a distinct input signature. The
scanner compares it again in full once no file is held out. A failed
marker write leaves the group `failed`, so the next run analyzes it again.

Chromaprint points summarize a window that starts at the point's timestamp,
so raw matches start and end early. Fixed leads measured against authored
intro chapters move both boundaries later.

Every ffmpeg attempt that detection makes (fingerprints, tail passes, and
silence detection) has a deadline of two minutes plus the running time of
the media it reads, so a ten-minute opening gets twelve minutes. Storage
that can play a file reads it at least as fast as it plays, so a run still
going at its deadline has almost always stalled; a host busy enough to
starve background decoding can also reach it. ffmpeg is killed and the run
fails as a `timeout`, which is not permanent: a fingerprint counts as a
failed extraction and leaves its group partial, a tail pass is stored
`failed` with backoff, and the other files carry on. A tail pass whose
hardware attempt times out tries software on a deadline of its own.

On initial collection, an episode with no audio and no prior fingerprint
does not count as a failed extraction. Intro detection skips a file whose
probe names no audio codec, and a run that ffmpeg ends because the file
has no audio stream to fingerprint
(`no_stream`) counts the same way. Nothing is stored for it, so it does
not keep its season group partial, and a group of only such files settles
as `not_found`. When rereading an older cached fingerprint for silences, a
missing codec or `no_stream` leaves the season group partial for retry as
described under [openings read again](#openings-read-again). The group's
input signature names each file (candidate or manual anchor) whose probe
names no audio, so a later probe that finds the audio sends the settled
group back to analysis.

If the probe reports audio and extraction returns no fingerprint points
without reporting a missing stream, the comparison lacks a possible
partner. The group stays partial and cannot override a chapter. The
scanner retries after the usual seven days and reuses the other files'
cached fingerprints.

## Recap offsets

Some releases omit a logo and recap but retain chapter times from the
longer cut. A chapter named `Recap` ending within the first three minutes
and before an intro gives a possible offset. Until the audio is compared,
the intro can serve its own file but cannot replace a provider answer,
supply a version copy, anchor another file or move audio edges.

The detector checks the recurring audio against both chapter edges. It
keeps the usual opening sample if that sample covers the entire predicted
intro without the recap. Otherwise it seeks to a window covering both
possible positions with 12 seconds of padding, provided the window fits
the existing duration budget. This replaces the opening sample and
invalidates the cached fingerprint for that file. If the file includes the
recap and the opening sample ends before the actual intro, the audio may
leave two provider timings unresolved.

The season signature includes the affected files and the online timings
being checked, so a settled season gets another comparison.

A season match rated at least 0.65, or a theme transferred by audio alignment,
can correct the chapter. Both edges must be displaced earlier by more than
five seconds, agree on the shift to within four seconds and match the
expected offset to within ten seconds to allow for a different studio logo.
When both adjusted chapter edges are within two seconds of the music,
the detector uses their precise times. Otherwise it uses the measured audio.
A version with no named intro can also be checked when its provider timing
matches a suspect chapter on another version of the episode in the same
group within three seconds of its runtime. Only the target file's audio
places that intro.

The result, `chromaprint:recap:v5`, keeps its audio confidence and outranks
the stale chapter and its silence extension. A complete season comparison
can replace the correction with another theme match rated at least 0.65
or withdraw it if it finds no match. A short recurring cue cannot replace
the correction. A probe that supplies a new chapter inconsistent with the
old correction lets the new chapter take its place.

## Confidence

Chromaprint confidence is the rate at which markers of the same kind covered
at least 80 percent of the authored intro chapter in replay:

| Marker | Confidence |
|---|---|
| At least 20 seconds, confirmed by two or more pairs, and within 1.5 seconds of the season's usual intro duration, which at least half the season's episodes share | 0.90 |
| Other markers of at least 20 seconds | 0.65 |
| Shorter than 20 seconds, confirmed by two or more pairs | 0.30 |
| Placed from an anchor (`chromaprint:anchor:v5`), any length | 0.90 |

A match shorter than 20 seconds that only one partner episode confirms is not
written: a recurring music cue is often shared by a single pair of episodes,
while a title card recurs across the season. Such a file first gets the wider
search, as a file with no match does, so a title card shared with episodes
outside its neighbor window still finds its partners. That search records
results for the file alone, so it changes no other file's match. Music cues
that several episodes share are still written, and they fall in the lower
rows because few of them match most of a season.

Chapter-based markers keep 0.95, and silence-extended chapters 0.98.
Contribution to online providers compares these values with each provider's
minimum confidence.

### Chapters and online markers

Between online providers, `markers.mergeProviderResults` picks one provider per
kind and keeps every range that provider returned for the kind. Each provider
is ranked by its best marker of that kind, compared with
`markers.mergeCandidate.better`: the highest confidence, then the lower
`fetch_priority`, then the higher submission count, then the provider ID. A
marker without a confidence, or with a non-finite one or one outside 0 to 1,
counts as 0 and loses to any rated one, but is still used when no other
provider has that kind. Confidences are compared as
each provider reports them, on their own scales; a marker below its provider's
`fetch_min_confidence` is left out before the comparison. `selectResults`
applies the current settings to fetched and cached answers alike, so a
settings change applies without a refetch.

Online and plugin markers normally outrank local ones. The marker writer,
`markers.CanWriteMarkerUpdate`, compares confidence for markers
placed from the file's own chapters (`chapter:v1`, `chapter:silence:v1`,
`chapter:silence:v2`, and `credits-chapter:v1`), which were authored for that
file. A provider can answer from a different copy. Subject to the
[recap check](#recap-offsets), the higher confidence wins and a tie goes
to the provider.

Two disjoint intros separated by 30 to 180 seconds between starts and
within one second of the same length may describe two cuts. The detector
can compare this file's audio even when a provider holds the intro. A
local chapter without a preceding recap or a current Chromaprint result
rated at least 0.65 takes precedence when it overlaps at least 80 percent
of both its own range and one of the two ranges. A verified recap
correction also wins over a single provider range shifted later by 30 to
180 seconds with a duration within five seconds of the correction. This
applies to refreshes and playback overlays. Other provider occurrences
keep their usual precedence.
Provider timing never supplies the bounds of a local detection.

Outside those cases, the episode chapter steps consider files whose marker
came online and offer the chapter when the writer would take it, judged on the
unrefined chapter, whose confidence silence refinement can only raise. Once
the chapter is stored, a later lookup returning the same online marker leaves
it in place, so neither side replaces the other on the next run. A file whose
online marker arrived first, through the 03:00 sync or lazy playback, gets its
chapter the next time local analysis of that kind covers its episode: the
scheduled run, a re-detection, or a playback or admin refresh that starts local
analysis because a file of the episode lacks a marker. Playback analyzes the
kinds the played file lacks; admin refresh then analyzes every enabled kind.
Both cover every version of the episode. The nightly movie pass does not list
movies whose online credits are a range, so a movie's credits chapter replaces
weaker online credits only on re-detection. It does list movies whose credits
are a provider's absent answer (below), since their bounds are NULL; there a
stronger credits chapter replaces the absent answer on the nightly run, and a
movie without one is skipped before its file is read.

### Absent answers

The host sets `accepts_absent` on every marker fetch, so a provider may answer
that an item has no segment of a kind: a `MarkerSegment` with `absent` set and
no bounds. `markerFromPluginSegment` maps it to a `Marker` with `Absent` set,
never to a range; a segment without bounds would otherwise default to the
whole file. Between providers an absent answer competes for its kind like a
marker, through the same comparator and minimum confidence. A provider that
returns both a range and an absent answer for one kind answered with the
range.

The writer stores an absent answer as a tombstone, the same shape a manual
clear stores: NULL bounds and no ranges, with the provider's source, ID,
algorithm, and confidence. `SegmentPayload.Absent` names that shape. Under
`CanWriteMarkerUpdate` it holds its kind like the provider's marker would: a
manual marker or clear keeps it out, it replaces scanner results, and a
chapter marker and an absent answer are weighed by confidence under the rule
above. With `markers.online_storage` set to `on_demand`, `ApplyResult` and
`OverlayOnline` project it the same way without saving it. A refreshed
provider that no longer gives the answer withdraws the tombstone like any
withdrawn range.

Local analysis treats a provider tombstone as that provider's marker: the
analyzer leaves the kind alone (`Candidate.hasHigherPriority`) unless the
chapter rule lets a chapter replace it, and lazy playback does not ask local
analysis for the kind. Playback, jellycompat, and the APIs read bounds, so a
tombstone is no marker to clients, as a manual clear is.

## Versions and caches

- `AlgorithmVersion` and `Config.ConfigHash` key the fingerprint cache.
  Changing either discards every cached fingerprint, and re-reading the audio
  of a large library takes days. Change them only when the fingerprint itself
  changes. `ConfigHash` covers only the analysis window; the intro duration
  bounds it once included are hashed as fixed legacy values.
- Fingerprints are `intro_fingerprint` rows in the per-file analysis
  artifact table, `media_intro_fingerprints`; see
  [artifact storage](media-sampling.md#artifact-storage) for its keys and
  statuses. Intro detection writes only `complete` rows. New rows use the
  `chromaprint+silence:v1` payload, little-endian: a point count and a
  silence count (`uint32` each), the raw points, then each silence as its
  start and end in whole milliseconds from the window start (`uint32` each).
  The stereo downmix ahead of `silencedetect` is the one the fingerprint
  already took, and `silencedetect` passes it through unchanged,
  so the points are byte for byte what a fingerprint-only run produces and the
  cache key did not change. Rows in the older `chromaprint:raw:uint32le`
  payload still load; their matches skip silence splitting and trimming rather
  than reading the opening again, unless
  [a chapter is in question](#openings-read-again).
- `AnalysisBehaviorVersion` is part of the season state key. Bump it to
  re-run every season comparison over cached fingerprints.
- The intro signature identifies files with a scanner chapter or a copy.
  This gives groups containing those files one more comparison using cached
  fingerprints. The scanner records which files it corrected so the next
  scheduled scan can skip the group while those corrections are in place.
  An older server can restore a rejected chapter or copy during a rolling
  upgrade or rollback. The next complete comparison on an upgraded server
  detects that change and can repair it from the cached fingerprints.
- Older servers treat both `chromaprint:displaced:v5` and
  `chromaprint:displaced-copy:v5` as unknown detectors. An old playback server
  can show both provider timings while the database holds one correction. An old
  provider refresh can store both timings in place of that correction. After
  upgrading the playback and marker servers, check the stored intro and the
  playback response with provider results. A stored pair needs a qualifying
  local match to resolve it again.
- A season group whose stored state settled it is skipped while its input
  signature is unchanged. The database clears a file's derived markers when
  its identity changes (hash, size, modification time, duration, item,
  episode, extra, or season and episode numbers) and stamps
  `media_files.markers_invalidated_at`. A rematch or a touched file changes
  nothing else the analysis reads, so the signature includes that stamp:
  the group is analyzed again and its markers come back, even when the
  invalidation lands while a run is analyzing the group. A file never
  invalidated adds nothing to the signature. Credits season state follows
  the same rule, and its signature also covers the files' chapter titles and
  bounds, since placed credits start on a nearby chapter boundary. A run
  without tail passes ignores the chapters when it checks for a group a
  tail-capable run settled, so changed chapters never let its audio-only
  result replace audio and video credits.
- These signatures are stored, so the bytes `InputSignature`,
  `groupInputSignature` and `creditsInputSignature` produce must not change:
  an upgrade that changes them analyzes every season on every server again.
  `TestStoredSeasonSignaturesDoNotChange` pins them.
- The scheduled run takes the seasons no run has tried yet first, then the ones
  tried longest ago (`ListEpisodeSeasons`), and orders a season's groups of both
  kinds the same way (`sortGroupJobs`). Before a worker starts on a group it
  stores the attempt, as a row of `intro_season_analysis_state` under
  `seasonAttemptHash` instead of an analysis hash. A group that fails, comes due
  or is cut off on every run therefore goes behind the others, so runs that a
  restart keeps cutting short still get to every group.
- An attempt only sets the order. It has its own row because the analysis it
  repeats can still count elsewhere: a server without tail passes keeps off a
  group a tail-capable run settled, even once the group's chapters change.
- A run lists the seasons once, when it starts, so a season added later waits
  for the next run. The chapter passes over a page record no attempt: a run cut
  short there leaves the page where it was in the order.
- The scheduled run records in `marker_season_checks` each season it finds
  nothing to do in, and does not load that season's files again while the
  record holds. Finding nothing to do means that every season group's stored
  analysis stands and no chapter marker in the season failed to write. The
  record holds a digest of the row versions (`xmin`) of the season's eligible
  files and of the season states the run reads, so any write to those rows
  brings the season back, whoever made it: a scan that changed a file, a probe,
  a marker edit, a rematch, or an unsettled analysis. The digest, the files and
  the season states are read in one snapshot, so a record never covers rows the
  run did not check, and a write during the check brings the season back. A
  season with a `partial` analysis comes back when that analysis stops standing.
- The chapter rules are code and have no version of their own, so a season
  check also names the server build, along with the analysis hashes. Each new
  build checks every season once. A build that cannot be told from another,
  such as a local one with uncommitted changes and no build date, records
  nothing and checks every season on every run.
- Row versions are transaction IDs, which mean nothing in another database
  cluster. Each record names the transaction that wrote it and holds only while
  that is its own row version, so one that a restore wrote back does not hold,
  unless the new cluster happens to load both it and the season's rows under
  the transaction IDs they had before. Silo's backups leave the records out.
  Any other write to a record, or deleting it, only costs that season one check.
- A run's marker kinds, and whether its ffmpeg can fingerprint and run tail
  passes, select the record, so servers that cover different ones do not
  replace each other's. A server without Chromaprint reads only chapters, so
  its record ignores the season states and holds while a season still waits for
  a comparison elsewhere.
- Every run still reads the row version of each eligible file. PostgreSQL's
  table write counters cannot replace that: they lag behind the commit, for as
  long as the writing session stays in its next transaction, and miss a session
  that turned `track_counts` off.
- Algorithm identifiers are stored with each marker. Between two scanner
  results, `markers.scannerAlgorithmPriority` decides which may replace the
  other before confidence is compared. A new identifier needs a rank above the
  one it supersedes, or re-analysis cannot overwrite what the old version
  wrote.
- `chromaprint:anchor:v5` and `chromaprint:v5` are one detector version to
  the marker writer (`markers.sameSeasonScoredVersion`), so the latest
  analysis replaces either with the other: a season that gains an anchor
  moves its files to the transferred intro, and one that loses its anchor
  goes back to the season comparison. Both are in the `chromaprint:` family
  that a complete comparison withdraws when it finds no intro.
- `SilenceConfigHash` covers the silence settings. Changing them re-queues
  chapter files the backfill already tried.

## Credits

Credits detection runs beside intro detection in the same task, playback
analysis, and admin refresh. Intro and credits season groups share one work
list, the ffmpeg limit, and the Chromaprint capability check. Each kind is
judged on its own: a file whose intro came from an online provider or a
manual edit can still get local credits, and local analysis never replaces
credits from a higher-priority source, except online credits rated below the
file's credits chapter ([above](#chapters-and-online-markers)).

Credits start in the file's tail window: the last 450 seconds of an episode,
or its last 40 percent when that is shorter. They last 15 to 450 seconds. An
end within 15 seconds of the end of the file becomes the end of the file.

1. **Chapters.** The last run of adjacent chapters titled like credits
   (`Credits`, `End Credits`, `End Titles`, `Outro`, case-sensitive `ED`,
   `ED2`, `ED: …`, `5. ED`, or `Ending`) is the credits (`credits-chapter:v1`,
   confidence 0.95), so an `ED` song followed by a `Credits` chapter is one
   segment. Titles that name an intro, a scene around the credits
   (`Post-Credits`, `Mid-Credits`, `After Credits`, `Pre-Credits`), the end
   of the credits (`Credits End`), or a generated `Chapter NN` are not
   credits. Neither is a credits or `Ending` title that names a scene
   (`Credits Scene`, `Stinger`, `Tag`, `Bonus`), though an `ED: …` song
   title may hold those words. A chapter that counts as credits only by
   `Ending` or `Outro` may last at most 180 seconds, in episodes and movies
   alike; a longer one is taken for the story's final scene, so it is not
   credits and does not join a run. The whole run must fit the tail window and
   length limits. The end is the next chapter's start, even within 15
   seconds of the end of the file, so a short scene after the credits keeps
   its own chapter; only a run that ends with the last chapter snaps to the
   end of the file. Chapter credits are authoritative, so they outrank every
   audio and video result. When a file's chapters no longer produce the
   chapter or version-copy credits stored for it, such as after a remux or a
   change to these title rules, analysis withdraws them and compares the
   season again. The credits comparison hashes normalized chapter titles,
   so if an upgrade rules out a chapter such as `Post – Credits` and the run
   stops after withdrawal, the next run can still find a replacement.
2. **Version copy.** Another file of the same episode whose duration is
   within three seconds copies the chapter result of the closest such
   version, keeping its distance from the end of the file (`credits-version-copy:v1`, confidence 0.85). Credits
   that ran to the end of the source run to the end of the copy.
3. **Tail audio and video.** Each episode's tail is read once and cached: a
   Chromaprint fingerprint of its audio, its silences, and statistics of
   every video keyframe (see [Tail pass](#tail-pass)). The fingerprints are
   compared across the season with the refined pair matcher the intros use:
   points timed `1365/11025` s apart and each alignment refined to a single
   point. A matched point's timestamp is where its roughly 2.4 seconds of
   audio begin, so the start moves 1.90 seconds later and the end 0.20
   seconds later. Points inside a tail silence of 2 seconds or more are left
   out of the alignment search, because every file ends on the same silent
   points and they would otherwise outvote the credits music. A match with
   less than 5 seconds of non-silent audio is dropped, and so is one whose
   points agree only weakly (quality under 2 of 7.5), as steady noise in
   unrelated scenes does. Pair matches are
   combined by intersection-over-union consensus, so episodes whose outros
   differ in length still agree; boundaries do not snap to chapters or to the
   end of the file during matching. The audio match and the
   keyframes are then combined per file (see [Combining](#combining)).

In an episode with chapters, credits placed from audio or video then start on
the nearest chapter boundary from 5 seconds before the placed start to 2
seconds after it, whatever the chapter is titled. The move is dropped when
the credits it leaves fail the checks below.

Before any credits marker other than a chapter's is written, it must start
inside the tail window and after the file's intro ends, last 15 to 450
seconds, end by the end of the file, and rate at least 0.55. A preview marker
that starts inside the credits ends them.

An episode alone in its season group has no partner to compare audio with;
with the tail pass available it still gets credits from chapters and video.

Playback analysis looks only for the kinds the played file lacks, so an
episode with an intro and no credits runs the credits steps alone. With
`markers.online_storage` set to `on_demand`, the played file includes the
online markers looked up for this playback, which are never saved; every
marker update sent to players during the analysis lays them back over the
stored row, where a manual marker still wins, and leaves out a stored
provider marker the lookup withdrew. Unlike an intro group, a
credits season group whose stored analysis still stands is not compared again
from playback: most episodes have no credits local analysis can find, and
every start would otherwise repeat the comparison. Admin refresh compares both
kinds again, and admin re-detection compares again the kinds it asks for:
the intro, the credits, or both.

### Tail pass

One ffmpeg run per file (`mediasample` `Window` over the tail, keyframes
only) produces the fingerprint when it is not cached, silences of at least
0.5 seconds at -50 dB, and for each video keyframe: the share of pixels
below luma 20, 26, and 32, and luma and saturation statistics, measured on
the center 90 by 80 percent of the picture scaled to 480 pixels wide. Audio
is read in full either way, so the video adds decode time but no reads. The
pass runs only for files whose credits local analysis may write and that
have no chapter credits; other files of the season get an audio-only
fingerprint. A file without audio gets its pass without audio. ffmpeg fails
the whole run when an output finds no stream, so when probe metadata names
audio the file cannot give, the pass runs again on the video alone and the
fingerprint is stored as having no audio. A pass that still finds no stream
lacks video, and an audio-only run decides the fingerprint. If ffmpeg lacks
a filter the pass needs, credits come from chapters and audio alone.

Video decoding dominates the pass's cost. On a host whose `playback.hw_accel`
resolves to VAAPI, QSV, or VideoToolbox (as chapter thumbnails resolve it,
on the `playback.hw_device` devices), the episode and movie tail passes
decode keyframes on the GPU first and in software if that fails (see
[media sampling](media-sampling.md#hardware-decode)). A GPU attempt that
fails because an output finds no stream is not a GPU failure: it logs no
hardware warning and skips software, which would fail the same way, so the
retry on the video alone runs on the GPU. Settings changes apply
to the next pass without a restart. A resolved backend is kept until the
playback probe cache is invalidated; when `auto` finds no hardware, as a
smoke probe that fails under GPU contention reports, it is asked again after
five minutes. On a shared VAAPI host, the episode pass
over a 4K HEVC episode took 12 seconds instead of 54 and about 38 seconds of
CPU instead of 87, audio included; a 1080p H.264 episode took 5 seconds
instead of 12. Tails are cached under the same key whichever decoder read
them.

Each keyframe is classified against the tail's black level, the 1st
percentile of its 10th-percentile luma, capped at 30:

- **Lettered:** a true-black background with text. At least 85 percent of
  the picture is below luma 32, the background is within 2 of the black
  level, saturation is near zero, and at least 75 percent is below a strict
  threshold about four levels above black (20, 26, or 32 by black level),
  with something at least 60 levels brighter. Dark scenes pass the loose
  test but not the strict one. In episodes, flat monochrome elevated-black
  slates (10th-percentile luma up to 24, flatness at most 4, at least 85
  percent below luma 26, maximum saturation at most 4, and contrast at least
  60) also classify as lettered.
- **Black:** the same background without text.
- **Card:** a flat background at least 24 levels above black, with text at
  least 60 levels from it and moderate saturation.
- **Mostly black:** passes every lettered test except coverage and contrast, with 70 to 85
  percent below luma 32. Dense columns of names and logos on black look like
  this.
- Anything else is story.

A run starts at a text keyframe (lettered or card), continues over text,
black, and mostly black keyframes no more than 20 seconds apart, and ends at
its last text keyframe. On episodes, a run holding at most three text
keyframes ends before at least 8 seconds of story so a stray early card or
dark shot cannot bridge onto the credits. A run counts when it spans at least
15 seconds, holds at least three text keyframes, and text is more than half of
its keyframes other than mostly black ones. Mostly black keyframes only join
text: they never start or end a run, and a start never moves back over them.
Clustering joins runs within 20 seconds. In episodes it also bridges a strong
earlier lettered roll (at least 30 seconds and six lettered keyframes, at least
half lettered) to a later run across a mid-credits break of up to 60 seconds.

### Combining

1. Chapter credits win (step 1).
2. A strong audio match (two or more confirming partners, and at least 20
   seconds or the season's usual duration) grows over runs that overlap it or
   lie within 20 seconds. The credits start at the first such run, or at the
   true black directly before it when that black all lies within 10 seconds
   of its first text, when three things hold: that point is at least half a
   second after the match starts, the match still covers 5 seconds of
   non-silent audio from there, and the keyframes between the match's start
   and that point show story. Up to ten keyframes must all be story or mostly
   black; a longer stretch needs 85 percent story and at most 10 percent
   text; with no keyframe in between, the one before the match decides. The
   match often begins on music over the last shot.
   Credits that video moved rate 0.05 higher, up to 0.95
   (`credits-audio:video:v2`); otherwise the match keeps its rating
   (`credits-audio:v2`: 0.90 when the season agrees on its duration, 0.65
   otherwise).
3. A run reaching the end of the file that starts more than 20 seconds after
   an audio match that stops early wins over the match, which is most likely
   a recurring cue.
4. A match one partner confirmed counts only with a run near it (0.65). An
   uncorroborated match must reach the end of the file, or be
   season-consistent (0.90) and at least 45 seconds long (credits over picture
   followed by a scene or preview).
5. Without usable audio, the last cluster of runs is the credits
   (`credits-video:v2`, 0.60 when at least half its text is on black, 0.55
   otherwise). It must end within 120 seconds of the end of the file (or 300
   seconds for a strong lettered roll followed by a long post-credits
   segment); an earlier run was a dark scene or a title card inside the
   story. Its start moves back over the true-black keyframes just before it,
   then to the end of a silence that lies between the last story keyframe and
   the credits.
6. An end within 15 seconds of the end of the file moves to it. On episodes
   two things can keep it off the end. When story keyframes follow the
   credits' last text to the end of the file for 8 to 15 seconds (at least
   two of them, not counting black at the very end), the credits end at the
   first of those keyframes. Otherwise, when a silence of at least 0.8
   seconds lies in the last 15 seconds, after the credits' last text run and
   at least 15 seconds into the credits, with 3.5 seconds or more left after
   it and 3 seconds of them not silent, the credits end where that silence
   starts: a preview or stinger follows. Then the guards above apply.

These rules were validated on frame-checked episodes and movies from several
series; every start they placed early was checked against frames and cut no
story.

Automatic contribution to online providers shares detected credits as it does
intros, when they meet the provider's minimum confidence. At the default 0.95,
that is chapter credits and season-agreed audio credits that video moved. For a
movie it is chapter credits alone: a movie's video credits rate 0.55 or 0.60, so
they are shared only with a provider whose minimum is set that low.

Credits versions and caches:

- Tail fingerprints are `credits_fingerprint` rows in the artifact table.
  Their `config_hash` is `mediaartifact.ConfigHash` of the kind and the tail window
  parameters, so they never share a key with intro fingerprints. A tail with
  no audio is stored `unusable`, and a failed extraction `failed` with
  backoff.
- Tail passes are `credits_tail` rows, keyed the same way by the pass
  parameters. Their payload (`credits-tail:v1`) holds an 18-byte record per
  keyframe (offset, the three black shares, and the luma and saturation
  statistics) followed by the silences. A tail is not decoded when the
  file's probe metadata shows no video or an all-intra codec such as ProRes
  or MJPEG. That check runs again on every analysis and is not stored, since
  a probe repair can correct the codec without changing the file; the credits
  season state's input signature covers it too. A tail is stored `unusable`
  after decoding when it has more than 5000 keyframes (`too_many_keyframes`)
  or fewer than one per 30 seconds (`sparse`), and when ffmpeg fails in a way
  the file itself causes (`invalid_data`, `no_stream`). Other failures are
  stored `failed` with backoff.
- `CreditsAnalysisConfigHash` keys credits season state, apart from intro
  state. It covers the fingerprint key and, when the analysis ran tail
  passes, the tail key, so a group settled while ffmpeg could not run tail
  passes is analyzed again once it can. A run without tail passes also skips
  a group a tail-capable run settled, under this or any earlier
  `CreditsBehaviorVersion`, so it cannot replace that run's audio and video
  credits with audio-only ones. Bump `CreditsBehaviorVersion` to re-run every
  credits comparison over cached fingerprints and tails; runs without tail
  passes keep off groups a tail-capable run settled before the bump.
- Credits algorithms rank in `markers.scannerAlgorithmPriority` as
  `credits-chapter:v1` (30), `credits-version-copy:v1` (28),
  `credits-audio:video:v2` (26), `credits-audio:v2` (25),
  `credits-video:v2` (23), superseding `credits-audio:video:v1` (22),
  `credits-audio:v1` (21), and `credits-video:v1` (12). Like Chromaprint
  intros, the latest `credits-audio:` result of one version replaces the
  stored one even at a lower confidence.

## Movie credits

Movies get local end credits, never intros, on a best-effort basis. A movie
has no season to compare audio with, so its credits come from chapters and
video alone. In validation, video found credits in 30 of 42 movies with known
credits: 13 within five seconds early to ten seconds late, 13 later than that,
and 4 early, all of which were checked against frames and cut no story. The
web UI labels the library switch "Detect credits markers (best effort)" for
movie libraries and leaves it off for new ones; series and mixed libraries
default to on. Mixed libraries cover both episodes and movies.

A movie file is analyzed when its item is a movie, it is not an episode or an
extra, it is not a part of a multi-part film, it is at least 1200 seconds
long, it is not missing, and its library is enabled, of type movies or mixed,
with marker detection on. Credits from a higher-priority source, such as an
online provider or a manual edit, are left alone, except online credits rated
below the movie's credits chapter, which re-detection replaces
([above](#chapters-and-online-markers)).

- **Chapters.** A credits chapter, by the episode title rules without
  `Ending`, which in a movie is as likely the story's ending, places the
  credits (`credits-chapter:v1`). It needs no ffmpeg. Chapter credits the
  movie's chapters no longer produce are withdrawn, and the tail pass runs
  in their place.
- **Tail pass.** Otherwise the movie's tail window, its last 900 seconds or
  last quarter when that is shorter, is sampled every three seconds: the
  keyframe at or before each time, with the episode tail pass's statistics
  and no audio (a `mediasample` `Samples` request). Thinning episode
  keyframes to one per three or four seconds left their accuracy unchanged,
  and in Matroska, MP4, and AVI files only the sampled stretches are read;
  other containers, such as MPEG-TS, read the whole tail for its keyframes
  (see [media sampling](media-sampling.md)). The result is stored
  as a `credits_tail` artifact with its own `config_hash`, so it never shares
  a key with an episode tail, under the same statuses and backoff. A usable
  tail is stored only after the credits placed from it are written, or none
  are found, so a movie whose analysis is canceled or fails before then
  keeps no complete tail and stays eligible for the next scheduled run.
- **Placing.** Keyframes are classified and grouped into runs as for
  episodes, and the last cluster of runs is the credits (`credits-video:v2`).
  It must end within 180 seconds of the end of the file and last 15 to 900
  seconds. Its start moves back over true black, then to the end of a
  silence between the story and the credits: for movies ffmpeg reads only
  the audio from ten seconds before to two seconds after the start video
  placed, and a silence cut off at the start of that read is not used. The
  silence read is not cached. Guards are the episode guards with the movie
  bounds.

The scheduled run analyzes movies after episodes, under the same cluster
lock and ffmpeg limit. It lists movies whose movie tail is not stored for the
file as it is now (complete, unusable, or failed on this server and still
backing off), newest first; files retried after a failure come last. Once a movie's tail is stored, the run does not
look at it again until the file changes; admin refresh and playback place its
credits again from the stored tail. A tail records the file's invalidation
time it was stored with (see [Versions and caches](#versions-and-caches)),
and settles the movie only while the file still has that time. After an
invalidation the run lists the movie, places its credits from the tail
without sampling it again, and stores the tail again with the new time,
which settles it, even when its silence pass times out. As for episodes, a tail ruled out by probe
metadata (no video, or an all-intra codec) is decided on every analysis and
never stored, and an unusable row an earlier build stored that way does not
keep a movie out. Such movies, like movies whose credits come from a chapter,
are listed on every run, but analyzing them reads no artifact and runs no
ffmpeg. Once the probe metadata no longer rules the tail out, a failed tail
pass replaces such a row, so the movie backs off like any other failure. The run lists movies 200 at a time, each page starting after the
last movie of the one before in that order, so a movie analyzed in this run
that is still eligible is not listed again in it. The run starts no new
movie, and lists no further page, once 60 minutes have passed since it
started listing movies, and then reports `movie_budget_exhausted`; the
remaining movies wait for the next run. When the run has a deadline, such as
a scheduled run with a max runtime, the episode pass stops early enough to
leave the movies that 60 minutes, or half the time left when the run starts if
that is shorter. It stops where a cancel stops it, keeping the season groups
it finished, reports `episode_budget_exhausted`, and the movie pass runs. A
server without Chromaprint, which runs its episodes and then a separate movie
pass under the cluster lock, leaves the same share when credits are on, even
if another server then holds the lock and runs the movies. A run without a
deadline, or one whose movie pass would list no movie, gives the episodes as
long as they take. Run summaries count
`movies_considered` (the movies the run listed) and
`movie_credits_markers_written`; the credits tail counters include movies.

Playback analysis of a movie without credits analyzes that file alone, with
playback priority. Admin refresh of a movie analyzes each of its files.

## Contribution

Providers with contribution enabled receive this server's markers through
`markers.ContributionService`: a manual save sends the saved kinds at once,
and the daily "Share detected markers" task (`contribute_markers`) sends the
scanner intros and credits of episodes and movies to providers with automatic
sharing on. It includes only markers at or above each provider's minimum
confidence and skips specials; its queries also leave out single parts of a
split movie or episode and files that combine several episodes, including for
resends and corrections. `Claim` refuses both for every caller, covering
automatic sharing, manual saves, and
`POST /api/v2/admin/files/{fileId}/contribute`.
Automatic sharing excludes intro chapters following a leading recap,
including silence refinements, and all version copies of intros, which
lack the source file's chapters. The candidate query and submission check
both apply this rule, including for markers awaiting another scan. Online
and plugin markers are never sent, so a provider's data does not reach
another provider through this server. Automated "nothing found" results are
never sent either: a detector that finds nothing is no evidence of absence.

A manual clear is sent as an absent submission (`absent` set, no times,
source `manual`, algorithm `manual:v1`, confidence 1), only to providers whose
marker capability declares `supports_absent`. Every clear path sends it: the
segment clear (`clearFileMarkerSegment`) and a clear inside a marker write
(`setFileMarkers`, `setItemMarkers`). Its content hash and claim carry NULL times,
which `currentAmendHashSQL` hashes as `ContentHash` does, so the amend check
below matches them against the stored tombstone.

Each attempt first claims a target in `marker_contributions`, keyed by
provider, kind, and `target_key`; a partial unique index allows one active
claim per target. The target key is the item kind, the provider's first
required external ID (or else TMDB, TVDB, then IMDb), the season and episode
(`0|0` for a movie), and the marker's algorithm. An active claim blocks every later payload for that
target, whatever times it carries, because most providers keep one submission
per account for each item. The algorithm is in the key so that a marker a new
detector version finds (`chromaprint:v4` to `chromaprint:v5`), or a manual
marker saved over a shared detection, is a new submission, while a re-analysis
that only rescores the same detector is not. Claims recorded before the key
carried the algorithm match no new key, so each marker they cover is offered
once more. A stale in-flight claim, a retryable error, and an `invalid` refusal
older than 30 days free the target. Before taking a target, `Claim` checks
under a share lock on the file row that the file still holds the marker the
payload describes (source, bounds, and algorithm), so a run that read the file
before a save or a new detection reports a superseded skip instead of sending
the old marker.

A provider whose marker capability declares `supports_amend` replaces its
earlier submission instead. For it, the target key is `file:<media_file_id>`,
so each file is its own target. The key names no external ID, so a submission
still in flight when the item's IDs change holds the target, and the next one
waits for it. The content hash also covers the episode's own IDs, the
numbering it follows, the file's hash and size, and the marker's source,
algorithm, and confidence in whole thousandths, so a corrected episode ID, a
file replaced at the same path, a new detection version, or a rescore is a
change. A claim whose
content hash differs from the new one is taken over once it is settled, even
as a `conflict`. Before taking over a target, `Claim` checks under its lock
that the payload's content hash is still the one the file's current state
gives (`currentAmendHashSQL`: the stored marker, the file's duration, hash
and size, and the item's IDs and episode numbering as the resolver reads
them), so an older save, or a run that read
the file before a save, a new detection, a re-probe, or a metadata change,
never replaces a newer payload at the provider.

`Claim` and both daily candidate queries use `currentAmendHashSQL`, which
must hash exactly as `newContributionRow` does; the database contract test
`TestContributionStoreAmendResubmitsChangedMarkers` checks that. The
queries offer a marker again when it no longer matches its active claim.

A save's background contribution tries each provider once and never waits,
and stops at the first rate limit. At a provider that supports amend,
the daily task sends what it did not: a skip behind another submission in
flight, a rate limit or other retryable error, or a run lost when its server
stopped. `CandidateManualCorrections` offers a manual marker of any kind, on
a movie or an episode, when the provider already has a `marker_contributions`
row for that file and segment and none of its active claims there has the
marker's current content hash. A change to the item's IDs therefore sends a
correction again. It offers a manual clear the same way, but only to a
provider that declares `supports_absent`. The run uses
`ContributeOptions.Corrections`, which `Claim` accepts only with such a row
(`ContributionRow.Correction`). It runs for every provider with contribution
enabled that supports amend, whether or not automatic sharing is on, before
the scanner passes. The state is in the database, so this works whichever
server saved. A manual marker or clear at a provider that holds nothing for
the file is never offered.

A provider without `supports_amend` cannot take a correction, so the daily
task resends it the manual marker itself when the save's submission did not
go through. `CandidateFailedManualSubmissions` returns each (file, provider,
kind) whose manual submission ended in a retryable error, an in-flight claim
past its lease, or an `invalid` refusal due for its recheck, while no manual
claim holds the segment. A detection's claim does not count, because its
target names its own algorithm. The run uses `ContributeOptions.Manual` with
that provider and kind, for every provider with contribution enabled that
lacks amend, after the corrections pass and before the scanner passes. A
manual clear is resent only to a provider that declares `supports_absent`.
Each resend names one provider, so a run of failures there ends only the
resend pass, and the scanner passes still run for the other providers. A
manual marker that never reached `Claim` (the save's server stopped first)
leaves no row and is not resent. Because a refused part leaves no row in
`marker_contributions`, a marker first saved by hand while the file is a part is
not sent on its own once the file becomes whole. The nightly task offers it only
if the provider already has a row for that file and kind that still qualifies
for a resend or correction.

A manual save of a kind whose bounds are both within a second of a marker an
online or plugin provider supplied, as the user was shown it, may repeat that
provider's data (`markers.KeepsProviderMarker`, which checks every occurrence
of the kind). The save stores that kind with source `manual` and algorithm
`manual:withheld:v1` instead of `manual:v1`, and no contribution path sends
it: not the save's own run, the daily task, an admin contribution, or an amend
resend, to any provider, including the one whose marker it kept. A save that
keeps an earlier withheld marker stays withheld. A manual clear of a kind
that, as the user was shown it, held an online or plugin provider's absent
answer, or an earlier withheld clear, repeats that answer
(`markers.KeepsProviderAbsence`); its tombstone stores `manual:withheld:v1`
the same way. The comparison uses the stored row, which is what a player is
shown unless online lookups run with `markers.online_storage` set to
`on_demand` (`PopulationService.ShowsStoredMarkers`). In that mode a player is
shown provider answers that each replica caches in its own memory for a while
and never stores, and a provider's answer can change between playback and the
save, so no lookup at save time can say which marker or answer the user saw.
Every kind such a save sets or clears is withheld, except a kind the file
already held as a `manual:v1` marker: no provider marker replaces one, and
since every other save in that mode is withheld, the kind already held it when
any editor still open loaded the file. A withheld marker or a manual clear
does not exempt a save, because an editor opened before the save that wrote it
may still show a provider's marker. Provenance is written with the marker in
one statement, so it survives restarts, races between saves, and changes to
the item's metadata. Everywhere else, including write priority, local
detection, the API, and jellycompat, `manual:withheld:v1` is a manual marker
like `manual:v1`. `/api/v2` reports the stored algorithm.

With stored markers, a save is compared with the row as it is when the save
arrives, not with what the editor showed, which the API does not send. If the
stored kind changes while an editor is open, through a provider refresh or
another user's save, a save that keeps the provider marker or answer the
editor showed can be stored as `manual:v1` and shared. Closing this needs the
save to name the state it edited, such as an `If-Match` precondition on the
`/api/v2` marker write.

Builds from before this rule do not know `manual:withheld:v1`. During a
rolling upgrade from one, an older replica can still send a withheld marker
when an admin contribution of that file reaches it, as it sends its own saves
that keep a provider's marker, until the last older replica is replaced.

The rule exists because TheIntroDB's terms forbid using its data to seed other
databases, so Silo must not pass a provider's marker on as if a person had
found it. It applies to every provider, the one the marker came from
included, so it stays one simple rule.

## Measuring accuracy

Files with authored intro chapters are ground truth for the Chromaprint path.
Cached fingerprints for those files can be replayed through
`CompareFingerprints` offline, with chapters removed so snapping cannot read
the answer. Report the share of files whose start and end both fall within one
and three seconds of the chapter bounds, and the median and 90th percentile
error per boundary. Evaluate a matcher change this way before changing
constants.

TheIntroDB's markers are a second reference. Look up a sample of episodes with
the plugin's own client, so the request matches what the server sends, and
compare them with a replay over cached fingerprints rather than stored
markers, which a provider marker replaces. Count only answers for a release
within two seconds of the file's duration, since other releases shift the
timings, and report entries with a confidence of at least 0.5 and two or more
submissions apart: single submissions are often wrong, and TheIntroDB credits
include anime openings, which `CheckCreditsPlacement` rejects. On 162 such
entries, almost all anime with chapter-snapped starts, intros without subtitle
refinement had both boundaries within three seconds for 93 percent of files.
Plex's own markers for the same media files are a third reference, with
different coverage: on 13,211
replayed files from a mostly non-anime library, 69 percent were within three
seconds and 90 percent within five; Plex intros end about 1.7 seconds earlier.
