# markerbench: accuracy of intro and credits detection

Replays the detector in `internal/intromarkers` over exported evidence and
scores where it puts intros and end credits. It needs no database and reads no
media. The repository holds the tool only. Exports and results describe a real
library, so keep them out of git, pull requests and evidence pages.

```bash
go build -trimpath -o /tmp/markerbench ./cmd/markerbench

# Replay detection. One run is one mode over one build of the detector.
/tmp/markerbench run -mode hidden -seasons seasons.jsonl.gz -movies movies.jsonl.gz -out runs/base

# Score it, or compare two runs over the same files (B minus A).
/tmp/markerbench score -labels labels.csv runs/base
/tmp/markerbench compare -labels labels.csv runs/base runs/change

# Check that the replay does what the server did.
/tmp/markerbench run -mode replay -seasons seasons.jsonl.gz -movies movies.jsonl.gz -out runs/replay
/tmp/markerbench fidelity runs/replay
```

To compare a change to the detector, build the tool before and after the change
and run both over the same input. `run.json` holds a digest of every line a run
included, including files that are not scored, because those still take part in
their season's comparison. `compare` refuses runs with different digests, modes
or labels, as well as run directories written before the digest existed.

`-series FILE` limits `run`, `score` and `compare` to the series listed in
`FILE`, one per line. `-seasons` and `-movies` can be repeated.
`score -cases FILE` also writes each file's result and cause. The same input
gives byte-identical output for any `-workers` value.

## Modes

| Mode | What detection sees |
|---|---|
| `hidden` | No chapters. The main score. |
| `renamed` | Chapters with their times, titled `Chapter NN`, so edges can still move onto those times. |
| `replay` | Chapters and stored markers as exported, for `fidelity`. |

`hidden` and `renamed` also drop stored markers and the preview start, because a
chapter or a provider may have set them. Every file then takes part in its
season's comparison, including files whose provider marker would hold them out
on the server.

## What a replay leaves out

The tool calls the functions the analyzer calls, but some production steps read
the media again or are not replayed:

- The server reads the audio near a movie's placed start and may move the start
  to the end of a silence. That read is not cached. `movie_silences` in the
  export holds the silences of the whole tail window and stands in for that
  read. Without that field, the movie is scored where video put the start.
- A chapter intro keeps its authored end. The server may extend it to a silence
  (`chapter:silence:v2`).
- Markers copied from another version of an episode are not replayed. A file
  that holds one keeps it unless a fresh intro chapter or comparison replaces
  or withdraws it.
- The server keeps some stored markers when later analysis does not repeat
  them: corrected intros, intros of a season it could not compare in full, and
  credits placed from audio or video. `replay` makes the same decision, and the
  file keeps its stored marker.
- Two provider timings that contradict each other let the server compare a file
  it would otherwise leave alone. The export has no such pairs, so `replay`
  holds these files out.

`fidelity` therefore reports chapter markers separately from the detector's own
results. It leaves out files that keep their stored marker, including copies
from another version, and prints how many there are, because comparing a stored
marker with itself proves nothing.

Otherwise `replay` follows the server's precedence: a chapter rated above a
provider's marker replaces it, a marker a person set or cleared stays, the
chapter pass withdraws stale chapter intros, and a comparison can correct a
chapter or withdraw an unmatched comparison intro. A file whose marker stays
with another source gets no marker.

## Input

JSON Lines, gzipped when the filename ends in `.gz`: one season of one library
per line, or one movie. `Season` and `File` in `input.go` define the fields.
Times are in seconds and IDs are random.

- A line must hold every file of the season, because the whole season determines
  how files are grouped.
- A season needs a `series`, which `compare` resamples by. A movie without one
  counts as its own series.
- `artifacts` holds stored payloads as they are in the database, still packed.
  An artifact is used only when it is complete and its format, duration and
  window match what the detector currently asks for. `hidden` and `renamed` runs
  warn about complete fingerprints they had to refuse.
- Every file needs a `duration`, and every episode file an `episode`. `run`
  refuses an export without them.
- `unchanged` marks a file whose season has not changed since the server stored
  its markers. `unchanged_intro` and `unchanged_credits` override it for one
  kind. `fidelity` compares only these files, and fails when there are none.
- `chapters[].title` is a class (`intro`, `credits` or `other`), not the real
  chapter title. `replay` assigns each class a title that the production rules
  read the same way as the original, using `opening_named`, `recap_prefix` and
  the exported truth when a class allows two readings. `run` warns about files
  where that did not work.
- `truth_intro` and `truth_credits` are what the production chapter rules read
  from the real titles.
- `set` is `no_intro` for seasons without an intro. Files there with generic
  chapter titles (`generic_chapter_titles`) are not scored unless a label keeps
  them.

## Making an export

The repository has no exporter because an export describes a real library. Read
in small batches with a statement timeout; `media_files` and
`media_intro_fingerprints` are large.

- Take whole seasons and every file admitted by `baseCandidateWhere` and
  `movieCandidateWhere` in `internal/intromarkers`. From `media_files`, read
  duration, chapters, stored markers, codecs, audio tracks and edition; from
  `episodes`, read the season; from `media_intro_fingerprints`, read `points`
  (payload) and `fingerprint_format` (format), mapping `kind`
  `intro_fingerprint` to `artifacts.intro`, `credits_fingerprint` to
  `artifacts.credits` and `credits_tail` to `artifacts.tail`. Where a file has
  several `config_hash` rows per `kind`, take the current one from the key
  functions in `internal/intromarkers`.
- Each artifact also needs `status`, `window_start`, `window_end`, `duration`
  and `point_count` from its row, plus `payload` in base64. `run` ignores any
  artifact whose `status` is not `complete`, without warning. A season also
  needs its `series` and `season_number`, and each of its files an
  `episode_number`.
- Leave out a `media_intro_fingerprints` row whose `file_hash` or `file_size`
  differs from the one in `media_files`. The server ignores it because the file
  was replaced, but the export carries neither value, so `run` cannot tell.
- Compute chapter classes, `opening_named`, `recap_prefix`, `truth_intro` and
  `truth_credits` with the production functions on the real chapter titles
  before dropping them. Leave out all titles, paths and people. Replace every ID
  with a random one, keeping file and episode ID order within a season because
  the matcher breaks ties by it.
- The server skips the tail pass on files with a credits chapter, so files with
  credits truth have no stored tail. To score video credits, run
  `creditsTailRequest` (`movieTailRequest` for movies) in
  `internal/intromarkers` on those files and export the result, encoded with
  `encodeCreditsTail`.
- To score movie credits as the server places them, read the silences of each
  movie's whole tail window with `movieSilenceRequest` and export them as
  `movie_silences`. The server does not store them.
- Only fingerprints cached since silences were added carry them
  (`chromaprint+silence:v1`); score files with and without silences separately
  (`score` prints both). Hold some series back before tuning, splitting by
  series and never by episode.

## Labels

Without `-labels`, the exported `truth_intro` and `truth_credits` are the truth.
A labels file corrects them without touching the export.
`markerbench labels RUN > labels.csv` writes one to start from.

| Column | Meaning |
|---|---|
| `file` | File ID in the export. |
| `kind` | `intro`, `credits` or `movie_credits`. |
| `start`, `end` | The true range. |
| `bounded` | `true` when another chapter follows the range. Empty takes the exported value. |
| `visible_start` | Credits only: the earliest time from which no story is on screen up to `start`. Empty when nobody has checked. |
| `status` | `keep`, `fix` or `drop`. |
| `reason` | Free text. Not read. |

- `keep` uses the times given, or the exported range when none are given. For an
  intro with neither, it confirms that the file has none.
- `fix` uses the times given. Without times, for an intro it says the file has
  none; for credits it leaves the file out, as `drop` does.
- `drop` leaves the file and kind out of every number.

Files not mentioned in the labels file keep the exported truth, and `score` and
`compare` print how many there are.

## Scores

Intros, files without an intro, episode credits and movie credits are scored
separately. The denominator is every file with truth, found or not; for files without an
intro, it is every file known to have none.

| Measure | Meaning |
|---|---|
| found | A marker was placed. |
| precise 2 s, 5 s | Intros: both edges within that distance. Credits: only the start. |
| wrong | The marker does not overlap the truth. It is not counted as early, over or short. |
| early | It starts more than 5 seconds before the truth. For credits with a `visible_start`, only when it also starts before that. |
| early unchecked | The part of `early` that has no `visible_start` and is counted as `early` to err on the safe side. |
| over | It ends more than 5 seconds after the truth. For credits, only when `bounded` is `true`. |
| short | It ends more than 5 seconds before the truth ends, and is not wrong. It skips no story and is not part of harmful. |
| harmful | Any of wrong, early and over. |
| false intro | An intro on a file that has none. |

A marker that starts late or ends early is imprecise but skips no story, so it
is not harmful.

`compare` estimates a 95% range for each difference by drawing whole series with
replacement 5,000 times with a fixed seed. Episodes of one series fail together,
so drawing individual files would make those ranges too narrow. `gained` and
`lost` count the files that changed each way.

## Failure tables

Each harmful or missed file gets one cause, built from the evidence detection
had, and the causes are ranked by count. The share is of all harmful files, or
all missed files, of that kind.

- **Harmful intros**: the symptom, whether the marker starts at 0:00, how the
  season agreed, whether silences were recorded, and how many other episodes
  had a fingerprint (the available partners). Detection does not report how many
  partners confirmed the match, but `season agrees` needs at least two.
- **Harmful credits**: the symptom, the evidence that placed the start, what the
  keyframes showed, and whether a scene follows.
- **Missed**: the first thing detection lacked, such as a fingerprint, another
  episode, or a sample that reaches the intro. When it lacked nothing, the
  evidence it did not accept.
