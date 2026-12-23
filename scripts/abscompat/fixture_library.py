#!/usr/bin/env python3
"""Build the audiobook library used to compare Silo's Audiobookshelf API with a
real Audiobookshelf server.

The generated books cover the layouts and formats clients trip over: a
chaptered M4B with embedded art, a two-disc book whose discs hold files with
the same names, a FLAC book with a folder cover and a Bonus folder, Opus, WAV,
raw ADTS AAC, an M4A with chapters, a loose file in the library root, a book
with a truncated part, and untagged books that only the folder names describe.
--librivox adds five public-domain LibriVox recordings (about 1 GB) for long,
real-world books: a two-book series in Author/Series/N - Title folders,
multi-file MP3 books, and M4B books with embedded chapters.

Usage: fixture_library.py OUT_DIR [--librivox]
Requires ffmpeg on PATH. Run it with `python3 -I`.
"""
import argparse
import json
import os
import subprocess
import sys
import tempfile
import urllib.parse
import urllib.request

AUTHOR, NARRATOR = "Ada Lab", "Noah Reader"

# (relative path, codec, seconds, tags, options)
BOOKS = [
    ("Ada Lab/Lab Saga/Lab Saga 1 - The Chaptered Book/The Chaptered Book.m4b", "m4b", 300,
     dict(title="The Chaptered Book", album="The Chaptered Book", artist=AUTHOR, composer=NARRATOR,
          grouping="Lab Saga #1", date="2001", genre="Science Fiction",
          comment="A single-file audiobook with chapters and embedded cover art."),
     dict(chapters=6, embedded_cover=True)),
    *[(f"Ada Lab/Lab Saga/Lab Saga 2 - The Disc Book/{disc}/{track:02d} - Part {track}.mp3", "mp3", 40,
       dict(title=f"Part {track}", album="The Disc Book", artist=AUTHOR, album_artist=AUTHOR,
            composer=NARRATOR, series="Lab Saga", **{"series-part": "2"}, track=str(track), disc=disc[-1]), {})
      for disc, track in [("CD1", 1), ("CD1", 2), ("CD2", 1), ("CD2", 2)]],
    *[(f"Lab Anthology/The FLAC Book/{track:02d}.flac", "flac", 30,
       dict(title=f"Track {track}", album="The FLAC Book", artist="Lab Anthology Authors", track=str(track)), {})
      for track in (1, 2)],
    ("Lab Anthology/The FLAC Book/Bonus/Interview.mp3", "mp3", 20, dict(title="Bonus interview"), {}),
    ("Opus Author/The Opus Book/The Opus Book.opus", "opus", 60, dict(title="The Opus Book", artist="Opus Author"), {}),
    ("Format Lab Loose Book.mp3", "mp3", 45, dict(title="Loose Book", artist="Root Author"), {}),
    ("Damaged Author/The Damaged Book/01.mp3", "mp3", 30, dict(album="The Damaged Book", artist="Damaged Author", track="1"), {}),
    ("Damaged Author/The Damaged Book/02.mp3", "mp3", 30, dict(album="The Damaged Book", artist="Damaged Author", track="2"),
     dict(truncate=True)),
    ("Wave Author/The WAV Book/The WAV Book.wav", "wav", 20, dict(title="The WAV Book"), {}),
    ("AAC Author/The ADTS Book/The ADTS Book.aac", "aac", 20, {}, {}),
    ("M4A Author/The M4A Book/The M4A Book.m4a", "m4a", 60,
     dict(title="The M4A Book", artist="M4A Author", composer="Read by Someone Else"), dict(chapters=3)),
]
FOLDER_COVERS = ["Lab Anthology/The FLAC Book/cover.jpg"]

CODEC_ARGS = {
    "mp3": ["-c:a", "libmp3lame", "-b:a", "64k"],
    "m4b": ["-c:a", "aac", "-b:a", "64k", "-f", "mp4"],
    "m4a": ["-c:a", "aac", "-b:a", "64k", "-f", "mp4"],
    "flac": ["-c:a", "flac"],
    "opus": ["-c:a", "libopus", "-b:a", "48k"],
    "wav": ["-c:a", "pcm_s16le"],
    "aac": ["-c:a", "aac", "-b:a", "64k", "-f", "adts"],
}

LIBRIVOX = [
    ("adventures_sherlock_holmes_rg_librivox",
     "Arthur Conan Doyle/Sherlock Holmes/1 - The Adventures of Sherlock Holmes", "64Kbps MP3"),
    ("memoirs_sherlock_holmes_1007_librivox",
     "Arthur Conan Doyle/Sherlock Holmes/2 - The Memoirs of Sherlock Holmes", "Audiobook"),
    ("alice_adventures_v_1208_librivox", "Lewis Carroll/Alice's Adventures in Wonderland", "Audiobook"),
    ("time_machine_1201_librivox", "H. G. Wells/The Time Machine", "64Kbps MP3"),
    ("war_worlds_v4_an_1907_librivox", "H. G. Wells/The War of the Worlds", "Audiobook"),
]


def ffmpeg(args):
    subprocess.run(["ffmpeg", "-hide_banner", "-loglevel", "error", "-y", *args], check=True)


def cover(path, colour="steelblue"):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    ffmpeg(["-f", "lavfi", "-i", f"color=c={colour}:s=600x600", "-frames:v", "1", path])


def chapters_file(directory, seconds, count):
    path = os.path.join(directory, "chapters.txt")
    step = seconds * 1000 // count
    with open(path, "w") as fh:
        fh.write(";FFMETADATA1\n")
        for i in range(count):
            fh.write(f"[CHAPTER]\nTIMEBASE=1/1000\nSTART={i * step}\nEND={(i + 1) * step}\ntitle=Chapter {i + 1}\n")
    return path


def make_book(root, rel, codec, seconds, tags, opts, scratch):
    out = os.path.join(root, rel)
    if os.path.exists(out):
        return
    os.makedirs(os.path.dirname(out), exist_ok=True)
    args = ["-f", "lavfi", "-i", f"sine=frequency=330:duration={seconds}"]
    maps = ["-map", "0:a"]
    if opts.get("chapters"):
        args += ["-i", chapters_file(scratch, seconds, opts["chapters"])]
        maps += ["-map_chapters", "1"]
    if opts.get("embedded_cover"):
        art = os.path.join(scratch, "art.jpg")
        cover(art, "darkorange")
        args += ["-i", art]
        maps += ["-map", f"{2 if opts.get('chapters') else 1}:v", "-c:v", "mjpeg", "-disposition:v", "attached_pic"]
    meta = []
    for key, value in tags.items():
        meta += ["-metadata", f"{key}={value}"]
    ffmpeg([*args, *maps, "-ac", "1", *CODEC_ARGS[codec], *meta, out])
    if opts.get("truncate"):
        size = os.path.getsize(out)
        with open(out, "r+b") as fh:
            fh.truncate(size // 2)


def fetch_librivox(root):
    def get(url):
        req = urllib.request.Request(url, headers={"User-Agent": "abscompat-fixture/1.0"})
        return urllib.request.urlopen(req, timeout=120)

    for ident, rel, fmt in LIBRIVOX:
        meta = json.load(get(f"https://archive.org/metadata/{ident}"))
        dest = os.path.join(root, rel)
        os.makedirs(dest, exist_ok=True)
        files = [f for f in meta["files"] if f.get("format") == fmt]
        jpegs = [f for f in meta["files"] if f.get("format") == "JPEG"][:1]
        for f in files + jpegs:
            out = os.path.join(dest, "cover.jpg" if f in jpegs else os.path.basename(f["name"]))
            if os.path.exists(out) and os.path.getsize(out) == int(f.get("size", -1)):
                continue
            url = f"https://archive.org/download/{ident}/{urllib.parse.quote(f['name'])}"
            with get(url) as resp, open(out + ".part", "wb") as fh:
                while chunk := resp.read(1 << 20):
                    fh.write(chunk)
            os.replace(out + ".part", out)
            print("fetched", os.path.join(rel, os.path.basename(out)), flush=True)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("out")
    ap.add_argument("--librivox", action="store_true", help="also download the LibriVox books (~1 GB)")
    a = ap.parse_args()
    root = os.path.abspath(a.out)
    with tempfile.TemporaryDirectory() as scratch:
        for rel, codec, seconds, tags, opts in BOOKS:
            make_book(root, rel, codec, seconds, tags, opts, scratch)
    for rel in FOLDER_COVERS:
        if not os.path.exists(os.path.join(root, rel)):
            cover(os.path.join(root, rel))
    if a.librivox:
        fetch_librivox(root)
    print("library ready:", root)


if __name__ == "__main__":
    sys.exit(main())
