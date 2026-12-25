import { describe, expect, it } from "vitest";

import { captionScreen, NO_CAPTIONS } from "./liveCaptions";

const cue = (text: string, line: number | "auto", position: number | "auto" = 10) => ({
  text,
  line,
  position,
});

describe("the rows of a caption screen", () => {
  it("keeps roll-up captions in the order they are read, whatever order the cues come in", () => {
    // The library lists the rows of the lower half from the foot up.
    const screen = captionScreen([
      cue("AND NOW THE WEATHER.", 15),
      cue("THAT'S ALL FROM THE HARBOUR.", 14),
      cue(">> GOOD EVENING.", 13),
    ]);
    expect(screen.rows.map((row) => row.text)).toEqual([
      ">> GOOD EVENING.",
      "THAT'S ALL FROM THE HARBOUR.",
      "AND NOW THE WEATHER.",
    ]);
    expect(screen.anchor).toBe("bottom");
  });

  it("gives a row that rolled up the same key, so it moves and is not drawn anew", () => {
    const before = captionScreen([cue("FIRST LINE.", 14), cue("SECOND LINE.", 15)]);
    const after = captionScreen([cue("SECOND LINE.", 15), cue("FIRST LINE.", 14)]);
    expect(after.rows.map((row) => row.key)).toEqual(before.rows.map((row) => row.key));
  });

  it("keeps how far in each row starts, from the leftmost one", () => {
    // Four columns a step of ten: a row two steps in starts eight columns in.
    const screen = captionScreen([cue("- Who is it?", 14, 30), cue("- The ferry.", 15, 50)]);
    expect(screen.rows.map((row) => row.indent)).toEqual([0, 8]);
    expect(captionScreen([cue("ALONE", 15, 40)]).rows[0]!.indent).toBe(0);
  });

  it("leaves captions placed at the top of the picture at the top", () => {
    expect(captionScreen([cue("[APPLAUSE]", 2), cue("NAME OF SPEAKER", 3)]).anchor).toBe("top");
    // Rows in both halves are one block, where the profile puts subtitles.
    expect(captionScreen([cue("ABOVE", 2), cue("BELOW", 14)]).anchor).toBe("bottom");
  });

  it("shows the text and not its markup, a cue of two lines as two rows, and nothing for blanks", () => {
    const screen = captionScreen([cue("<i>whispering</i> Over here.\n<c.yellow>Quickly!</c>", 14)]);
    expect(screen.rows.map((row) => row.text)).toEqual(["whispering Over here.", "Quickly!"]);
    expect(captionScreen([cue("   ", 15), cue("", 14)])).toBe(NO_CAPTIONS);
    expect(captionScreen(null)).toBe(NO_CAPTIONS);
    // A cue with no row of its own goes after the ones that have one.
    expect(
      captionScreen([cue("NO ROW", "auto", "auto"), cue("ROW 14", 14)]).rows.map((row) => row.text),
    ).toEqual(["ROW 14", "NO ROW"]);
  });
});
