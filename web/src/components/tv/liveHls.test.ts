// @vitest-environment jsdom
import Hls, { type HlsConfig, type LoaderCallbacks, type PlaylistLoaderContext } from "hls.js";
import { afterEach, expect, it, vi } from "vitest";

import { asksAgain, countPartsOf, goByParts, liveHlsConfig, playsParts } from "./liveHls";

const ORIGIN = "https://tv.example.test/api/v2/tv/live/s/grant-1/";

/** Four segments of two seconds, the last ones in parts too, and a longer one that is still written. */
function growing(parts: number) {
  const partsOf = (segment: number, count: number) =>
    Array.from(
      { length: count },
      (_, i) =>
        `#EXT-X-PART:DURATION=0.5,URI="part_${segment}_${i}.ts"${i === 0 ? ",INDEPENDENT=YES" : ""}`,
    );
  return [
    "#EXTM3U",
    "#EXT-X-VERSION:6",
    "#EXT-X-TARGETDURATION:6",
    "#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,PART-HOLD-BACK=6.0",
    "#EXT-X-PART-INF:PART-TARGET=0.5",
    "#EXT-X-MEDIA-SEQUENCE:1",
    ...[1, 2, 3, 4].flatMap((n) => [...partsOf(n, 4), "#EXTINF:2.0,", `seg_${n}.ts`]),
    ...partsOf(5, parts),
    `#EXT-X-PRELOAD-HINT:TYPE=PART,URI="part_5_${parts}.ts"`,
    "",
  ].join("\n");
}

let playlist = growing(6);
const asked: string[] = [];

/** The answers that are held: a reload that names the part it waits for. */
const held: (() => void)[] = [];

/** Answers playlists, and nothing else. hls.js reckons with when it did. */
class Playlists {
  context = null;
  stats = {
    aborted: false,
    loaded: 1,
    retry: 0,
    total: 1,
    chunkCount: 0,
    bwEstimate: 0,
    loading: { start: performance.now(), first: performance.now(), end: performance.now() },
    parsing: { start: 0, end: 0 },
    buffering: { start: 0, first: 0, end: 0 },
  };
  destroy() {}
  abort() {}
  load(
    context: PlaylistLoaderContext,
    _config: unknown,
    callbacks: LoaderCallbacks<PlaylistLoaderContext>,
  ) {
    const data = context.url.endsWith("master.m3u8")
      ? "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=4000000\nindex.m3u8\n"
      : playlist;
    asked.push(context.url.slice(ORIGIN.length));
    const answer = () =>
      callbacks.onSuccess({ url: context.url, data, code: 200 }, this.stats, context, null);
    if (context.url.includes("_HLS_msn")) held.push(answer);
    else queueMicrotask(answer);
  }
}

let player: Hls | null = null;
afterEach(() => {
  player?.destroy();
  player = null;
  playlist = growing(6);
  asked.length = 0;
  held.length = 0;
  vi.restoreAllMocks();
});

/** hls.js with the channel's playlist, going by whole segments. */
async function byWholeSegments() {
  const hls = new Hls({
    ...liveHlsConfig(true),
    lowLatencyMode: false,
    loader: Playlists as unknown as HlsConfig["loader"],
  });
  player = hls;
  hls.loadSource(`${ORIGIN}master.m3u8`);
  await new Promise((resolve) => hls.once(Hls.Events.LEVEL_UPDATED, resolve));
  return hls;
}

// The version in use is asked, since what goByParts sets is not part of hls.js's API.
it("goes back to parts within the segment that is still written", async () => {
  const hls = await byWholeSegments();
  const details = hls.latestLevelDetails!;
  const loader = (hls as unknown as { streamController: Record<string, unknown> })
    .streamController as {
    startFragRequested: boolean;
    fragPrevious: unknown;
    fragmentTracker: { getState: (frag: { sn: number }) => string };
    getNextFragment: (from: number, of: typeof details) => { sn: number } | null;
  };
  // All there is of whole segments is loaded.
  for (const frag of details.fragments) countPartsOf(hls, { frag, part: null } as never);
  const newest = details.fragments.at(-1)!;
  loader.startFragRequested = true;
  loader.fragPrevious = newest;
  loader.fragmentTracker.getState = ({ sn }) => (sn <= 4 ? "OK" : "NOT_LOADED");
  const next = () => loader.getNextFragment(newest.end, details)?.sn;

  expect(next()).toBeUndefined();
  hls.lowLatencyMode = true;
  expect(next()).toBeUndefined();
  goByParts(hls, true);
  expect(next()).toBe(5);
});

// By whole segments it asks for the next playlist when another segment is due. That is
// up to six seconds after one that ended with a whole segment.
it.each([
  ["a segment that is still written", 6, "_HLS_msn=5&_HLS_part=6"],
  ["a whole segment", 0, "_HLS_msn=5&_HLS_part=0"],
])("asks for the next part at once after a playlist that ends with %s", async (_, parts, next) => {
  playlist = growing(parts);
  const hls = await byWholeSegments();
  goByParts(hls, false);
  await Promise.resolve();
  const before = asked.length;
  goByParts(hls, true);
  expect(asked.slice(before)).toEqual([`index.m3u8?${next}`]);
});

// A source that stood still is waited for at the server. hls.js would come back in three
// seconds, half of what the longest segment could last. By whole segments it asks for a part
// that is there, is answered at once, and hears of the segment as late.
it.each([
  ["parts", true, "_HLS_msn=5&_HLS_part=6"],
  ["whole segments", false, "_HLS_msn=5"],
])(
  "waits at the server again when a playlist brought nothing new, by %s, unless it came at once",
  async (_, byParts, wanted) => {
    const hls = await byWholeSegments();
    hls.on(Hls.Events.LEVEL_UPDATED, asksAgain(hls));
    goByParts(hls, byParts);
    const next = `index.m3u8?${wanted}`;
    await vi.waitFor(() => expect(held).not.toHaveLength(0));
    asked.length = 0;

    let now = performance.now();
    vi.spyOn(performance, "now").mockImplementation(() => now);
    /** The server answers with the same playlist after so long. What is asked for last stands. */
    const answerAfter = async (ms: number) => {
      now += ms;
      held.shift()!();
      await Promise.resolve();
      return asked.splice(0).slice(-1);
    };
    expect(await answerAfter(3_600)).toEqual([next]);
    expect(await answerAfter(3_600)).toEqual([next]);
    // It held as many as it does.
    expect(await answerAfter(20)).toEqual([]);
  },
);

it("goes by parts where hls.js has a MediaSource that keeps what is loaded", () => {
  const source = { isTypeSupported: () => true };
  vi.stubGlobal("MediaSource", source);
  expect(playsParts()).toBe(true);
  // hls.js prefers this one. Safari has both, and an iPhone this one alone.
  vi.stubGlobal("ManagedMediaSource", source);
  expect(playsParts()).toBe(false);
  vi.stubGlobal("MediaSource", undefined);
  expect(playsParts()).toBe(false);
});
