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

To compare a change to the detector, build the tool on each side of it and run
both over the same input. `-series FILE` limits `run`, `score` and `compare` to
the series a file names, one per line. `-seasons` and `-movies` can be repeated.
`score -cases FILE` also writes each file's result and cause. The same input
gives byte-identical output for any `-workers`.

## Modes

| Mode | What detection sees |
|---|---|
| `hidden` | No chapters. The main score. |
| `renamed` | Chapters with their times, titled `Chapter NN`, so edges can still move onto them. |
| `replay` | Chapters and stored markers as exported, for `fidelity`. |

`hidden` and `renamed` also drop stored markers and the preview start, because a
chapter or a provider may have set them. Every file then takes part in its
season's comparison, including files whose provider marker would hold them out
on the server.

## What a replay leaves out

The tool calls the functions the analyzer calls, but some production steps read
the media again:

- The server reads the audio near a movie's placed start and may move the start
  to the end of a silence. That read is not cached. `movie_silences` in the
  export, the silences of the whole tail window, stands in for it. Without that
  field the movie is scored where video put the start.
- A chapter intro keeps its authored end. The server may extend it to a silence
  (`chapter:silence:v2`).
- Markers copied from another version of an episode are not replayed.
- Two provider timings that contradict each other let the server compare a file
  it would otherwise leave alone. The export has no such pairs, so `replay`
  holds these files out.

`fidelity` therefore reports chapter markers and copies apart from the
detector's own results.

## Input

JSON Lines, gzipped when the name ends in `.gz`: one season of one library per
line, or one movie. `Season` and `File` in `input.go` define the fields. Times
are in seconds and IDs are random.

- A line must hold every file of the season, because the season decides groups.
- `artifacts` holds stored payloads as they are in the database, still packed. An
  artifact counts only when its duration and window are the ones the detector
  would ask for now. `run` warns about complete fingerprints it had to refuse.
- `chapters[].title` is a class (`intro`, `credits` or `other`). `replay` gives
  each class a title the production rules read the same way, using
  `opening_named`, `recap_prefix` and the exported truth where a class leaves
  two readings open. `run` warns about files where that did not work.
- `set` is `no_intro` for seasons without an intro. Files there whose chapter
  titles say nothing are not scored unless a label keeps them.

## Labels

Without `-labels`, the exported chapters are the truth. A labels file corrects
them without touching the export. `markerbench labels RUN > labels.csv` writes
one to start from.

| Column | Meaning |
|---|---|
| `file` | File ID in the export. |
| `kind` | `intro`, `credits` or `movie_credits`. |
| `start`, `end` | The true range. |
| `bounded` | `true` when another chapter follows the range. Empty takes the exported value. |
| `visible_start` | Credits only: the earliest time from which no story is on screen up to `start`. Empty when nobody has checked. |
| `status` | `keep`, `fix` or `drop`. |
| `reason` | Free text. Not read. |

- `keep` without times uses the exported range. For an intro with no exported
  range, it confirms that the file has none.
- `fix` uses the times given. Without times, it says the file has no such marker.
- `drop` leaves the file and kind out of every number.

Files the labels do not mention keep the exported truth, and the score says how
many there are.

## Scores

Intros, files without an intro, episode credits and movie credits are scored
apart. The denominator is every file with truth, found or not.

| Measure | Meaning |
|---|---|
| found | A marker was placed. |
| precise 2 s, 5 s | Intros: both edges within that distance. Credits: the start. |
| wrong | The marker does not overlap the truth. |
| early | It starts more than 5 seconds before the truth. For credits, only when it also starts before `visible_start`. |
| early unchecked | The part of `early` that has no `visible_start` and is counted to be safe. |
| over | It ends more than 5 seconds after the truth. For credits, only when another chapter follows. |
| harmful | Any of wrong, early and over. |
| false intro | An intro on a file that has none. |

A marker that starts late or ends early is imprecise but skips no story, so it
is not harmful.

`compare` draws whole series with replacement 5,000 times with a fixed seed.
Episodes of one series fail together, so drawing files would make the ranges too
narrow. `gained` and `lost` count the files that changed each way.

## Failure tables

Each harmful or missed file gets one cause, built from the evidence detection
had, and the causes are ranked by count. The share is of all harmful, or all
missed, files of that kind.

- **Harmful intros**: the symptom, whether the marker starts at 0:00, how the
  season agreed, whether silences were recorded, and how many other episodes
  had a fingerprint. Those are the partners available. Detection does not
  report how many confirmed the match, but `season agrees` needs at least two.
- **Harmful credits**: the symptom, the evidence that placed the start, what the
  keyframes showed, and whether a scene follows.
- **Missed**: the first thing detection lacked, such as a fingerprint, another
  episode, or a sample that reaches the intro. When it lacked nothing, the
  evidence it did not accept.
