import { describe, expect, it } from "vitest";

import type { AdminTvGuideSource, AdminTvJob, AdminTvSource } from "@/api/v2/adminTvLive";

import {
  addressBody,
  addressProblem,
  emptyAddress,
  followJob,
  guideSourceDetailsOf,
  guideSourcePatch,
  numberStartOf,
  JOB_GIVE_UP_MS,
  JOB_POLL_MS,
  JobStillRunning,
  parseHeaders,
  sourceChannelQuery,
  sourceDetailsOf,
  sourcePatch,
  switchEdits,
  streamLimitOf,
  sourceOfFile,
} from "./liveLogic";
import { guideAdvice, sourceAttention } from "./sourceHealth";

const source = (over: Partial<AdminTvSource> = {}): AdminTvSource => ({
  id: "s1",
  etag: '"s"',
  kind: "playlist",
  name: "Antenna",
  enabled: false,
  config_present: true,
  stream_limit: 2,
  number_mode: "source",
  refresh_interval_seconds: 21600,
  status: "ok",
  channel_count: 3,
  present_count: 3,
  enabled_count: 0,
  present_enabled_count: 0,
  number_start: 1,
  mapped_count: 0,
  unmapped_count: 3,
  removal_due_count: 0,
  removal_stalled: false,
  new_channels: "off",
  followed_groups: [],
  created_at: "2026-01-02T09:00:00.000Z",
  updated_at: "2026-01-02T09:00:00.000Z",
  remove_unlisted_after_days: 7,
  changes_heavily: false,
  infer_program_kinds: true,
  ...over,
});

const job = (state: AdminTvJob["state"], over: Partial<AdminTvJob> = {}): AdminTvJob => ({
  id: "job-1",
  kind: "source_refresh",
  target_id: "s1",
  state,
  terminal: state === "succeeded" || state === "failed",
  created_at: "2026-01-02T09:00:00.000Z",
  forced: false,
  ...over,
});

describe("a source's channel list", () => {
  it("asks the server for the channels of one state, group and search", () => {
    expect(sourceChannelQuery("all", "", null)).toEqual({});
    expect(sourceChannelQuery("on", "", null)).toEqual({ enabled: true });
    expect(sourceChannelQuery("off", "news", "Sports")).toEqual({
      enabled: false,
      q: "news",
      group: "Sports",
    });
    expect(sourceChannelQuery("noGuide", "", null)).toEqual({ matched: false });
    expect(sourceChannelQuery("gone", "", null)).toEqual({ present: false });
    expect(sourceChannelQuery("unplayable", "", null)).toEqual({ playable: false });
  });
});

describe("turning many channels on", () => {
  it("names them in switches of at most 10,000", () => {
    const ids = Array.from({ length: 25_000 }, (_, index) => `ch-${index}`);
    const edits = switchEdits(ids, true);
    expect(edits.map((edit) => edit.channel_ids?.length)).toEqual([10_000, 10_000, 5_000]);
    expect(edits[0]).toMatchObject({ enabled: true });
    expect(switchEdits([], false)).toEqual([]);
  });
});

describe("an address", () => {
  it("sends nothing while the stored one is kept", () => {
    expect(addressBody(emptyAddress("keep"))).toBeUndefined();
    expect(addressProblem(emptyAddress("keep"))).toBeNull();
  });

  it("sends a web address with its switch and headers, or a file by itself", () => {
    expect(
      addressBody({
        mode: "url",
        value: " https://example.test/list ",
        allowPrivate: true,
        headers: "User-Agent: Silo\n\nX-Token: a:b",
      }),
    ).toEqual({
      url: "https://example.test/list",
      allow_private: true,
      headers: { "User-Agent": "Silo", "X-Token": "a:b" },
    });
    expect(
      addressBody({ mode: "file", value: "lists/home.txt", allowPrivate: true, headers: "A: b" }),
    ).toEqual({ file: "lists/home.txt", allow_private: true });
    // A file has no request, so no headers; its streams can still be on a private network.
    expect(
      addressBody({ mode: "file", value: "lists/home.txt", allowPrivate: false, headers: "" }),
    ).toEqual({
      file: "lists/home.txt",
    });
  });

  it("names what is wrong before anything is sent", () => {
    const draft = (over: Partial<ReturnType<typeof emptyAddress>>) => ({
      ...emptyAddress("url"),
      ...over,
    });
    expect(addressProblem(draft({}))).toBe("empty");
    expect(addressProblem(draft({ value: "ftp://example.test/x" }))).toBe("notWeb");
    expect(addressProblem(draft({ value: "http://my host/x" }))).toBe("malformed");
    expect(
      addressProblem(draft({ value: "http://example.test/x", headers: "ok: 1\nbroken" })),
    ).toEqual({
      headerLine: 2,
    });
    expect(addressProblem(draft({ value: "http://name:secret@example.test/x" }))).toBe("userInfo");
    expect(addressProblem(draft({ mode: "file", value: "../etc/passwd" }))).toBe("filePath");
    expect(addressProblem(draft({ mode: "file", value: "/srv/list.txt" }))).toBe("filePath");
    expect(addressProblem(draft({ mode: "file", value: "lists/home.txt" }))).toBeNull();
    expect(parseHeaders("Name value")).toEqual({ line: 1 });
  });
});

describe("a source's form", () => {
  it("writes only what changed, and no address unless one was typed", () => {
    const stored = source();
    expect(sourcePatch(sourceDetailsOf(stored), stored, emptyAddress("keep"))).toEqual({});
    expect(
      sourcePatch(
        { ...sourceDetailsOf(stored), name: " Roof ", streamLimit: "4", refreshSeconds: 0 },
        stored,
        { ...emptyAddress("url"), value: "https://example.test/new" },
      ),
    ).toEqual({
      name: "Roof",
      stream_limit: 4,
      refresh_interval_seconds: 0,
      playlist: { url: "https://example.test/new" },
    });
  });

  it("never writes a tuner's stream limit, which the device sets", () => {
    const stored = source({ kind: "tuner", stream_limit: 2 });
    const patch = sourcePatch({ ...sourceDetailsOf(stored), streamLimit: "9" }, stored, {
      ...emptyAddress("url"),
      value: "http://192.0.2.10",
    });
    expect(patch).toEqual({ tuner: { base_url: "http://192.0.2.10" } });
  });

  it("writes list order with its first number, and the first number alone when that changes", () => {
    const stored = source();
    expect(
      sourcePatch(
        { ...sourceDetailsOf(stored), numberMode: "list_order", numberStart: "100" },
        stored,
        emptyAddress("keep"),
      ),
    ).toEqual({ number_mode: "list_order", number_start: 100 });
    const listed = source({ number_mode: "list_order", number_start: 100 });
    expect(sourceDetailsOf(listed).numberStart).toBe("100");
    expect(
      sourcePatch(
        { ...sourceDetailsOf(listed), numberStart: " 500 " },
        listed,
        emptyAddress("keep"),
      ),
    ).toEqual({ number_start: 500 });
    // Another mode keeps the stored start, whatever was typed.
    expect(
      sourcePatch(
        { ...sourceDetailsOf(stored), numberMode: "ignore", numberStart: "9" },
        stored,
        emptyAddress("keep"),
      ),
    ).toEqual({ number_mode: "ignore" });
  });

  it("takes a first number from 1 to 1,000,000", () => {
    expect(numberStartOf("1")).toBe(1);
    expect(numberStartOf("1000000")).toBe(1_000_000);
    expect(numberStartOf("1000001")).toBeNull();
    expect(numberStartOf("0")).toBeNull();
    expect(numberStartOf("1.5")).toBeNull();
    expect(numberStartOf("")).toBeNull();
  });

  it("takes a stream limit of 1 or more", () => {
    expect(streamLimitOf("3")).toBe(3);
    expect(streamLimitOf("16")).toBe(16);
    expect(streamLimitOf("17")).toBeNull();
    expect(streamLimitOf("0")).toBeNull();
    expect(streamLimitOf("two")).toBeNull();
    expect(streamLimitOf("")).toBeNull();
  });
});

describe("following a refresh job", () => {
  const now = () => Promise.resolve();

  it("reads until the job ends and reports each step", async () => {
    const answers = [job("running"), job("succeeded", { finished_at: "2026-01-02T09:00:05.000Z" })];
    const seen: string[] = [];
    const done = await followJob(job("queued"), async () => answers.shift()!, {
      signal: new AbortController().signal,
      wait: now,
      onUpdate: (step) => seen.push(step.state),
    });
    expect(done?.state).toBe("succeeded");
    expect(seen).toEqual(["running", "succeeded"]);
  });

  it("stops at once when the server no longer knows the job: unknown, not failed", async () => {
    let reads = 0;
    const done = await followJob(
      job("running"),
      async () => {
        reads += 1;
        return null;
      },
      { signal: new AbortController().signal, wait: now },
    );
    expect(done).toBeNull();
    expect(reads).toBe(1);
  });

  it("does not read a job that was answered already finished", async () => {
    const done = await followJob(
      job("failed", { failure: "unreachable" }),
      async () => {
        throw new Error("not read");
      },
      { signal: new AbortController().signal, wait: now },
    );
    expect(done?.failure).toBe("unreachable");
  });

  it("tries a failed read again, and gives up after four in a row", async () => {
    let reads = 0;
    const done = await followJob(
      job("running"),
      async () => {
        reads += 1;
        if (reads < 3) throw new Error("offline");
        return job("succeeded");
      },
      { signal: new AbortController().signal, wait: now },
    );
    expect(done?.state).toBe("succeeded");
    await expect(
      followJob(
        job("running"),
        async () => {
          throw new Error("offline");
        },
        { signal: new AbortController().signal, wait: now },
      ),
    ).rejects.toThrow("offline");
  });

  it("gives up on a job that never ends and says so, without calling it failed", async () => {
    let clock = 0;
    let reads = 0;
    await expect(
      followJob(
        job("running"),
        async () => {
          reads += 1;
          return job("running");
        },
        {
          signal: new AbortController().signal,
          wait: async (ms) => {
            clock += ms;
          },
          now: () => clock,
        },
      ),
    ).rejects.toBeInstanceOf(JobStillRunning);
    expect(reads).toBeGreaterThan(10);
    expect(clock).toBeLessThanOrEqual(JOB_GIVE_UP_MS + JOB_POLL_MS);
  });

  it("stops when the page goes away", async () => {
    const controller = new AbortController();
    await expect(
      followJob(
        job("running"),
        async () => {
          controller.abort();
          return job("running");
        },
        { signal: controller.signal, wait: now },
      ),
    ).rejects.toThrow();
  });
});

it("calls for the administrator when a source keeps failing, not at its first failure", () => {
  const at = "2026-01-02T09:00:00.000Z";
  const failed = {
    enabled: true,
    status: "failed",
    consecutive_failures: 1,
    next_retry_at: at,
  } as const;
  expect(sourceAttention(source({ enabled: true }))).toBeUndefined();
  expect(sourceAttention(source(failed))).toBeUndefined();
  expect(sourceAttention(source({ ...failed, consecutive_failures: 2 }))).toBe("failing");
  // Nothing tries again by itself: the first failure stays until someone acts.
  expect(sourceAttention(source({ ...failed, next_retry_at: undefined }))).toBe("failing");
  // A server that does not count yet, and a source that is not read at all.
  expect(sourceAttention(source({ enabled: true, status: "failed" }))).toBe("failing");
  expect(
    sourceAttention(source({ ...failed, enabled: false, consecutive_failures: 9 })),
  ).toBeUndefined();
  expect(sourceAttention(source({ enabled: true, status: "held" }))).toBe("held");
  // A guide that lost a few of many listings is an ordinary week.
  const guide = (channels_lost: number) =>
    ({ enabled: true, status: "ok", channel_count: 1000, channels_lost }) as AdminTvGuideSource;
  expect(sourceAttention(guide(12))).toBeUndefined();
  expect(sourceAttention(guide(60))).toBe("lost");
});

it("sends the administrator to a guide source with a problem before blaming the channels", () => {
  const at = "2026-01-02T09:00:00.000Z";
  const guide = (over: Partial<AdminTvGuideSource>) =>
    ({ enabled: true, status: "ok", channel_count: 9, ...over }) as AdminTvGuideSource;
  const failing = guide({ status: "failed", consecutive_failures: 4, last_refresh_at: at });
  expect(guideAdvice([guide({})], false)).toBe("read");
  expect(guideAdvice([guide({})], true)).toBe("behind");
  expect(guideAdvice([guide({ status: "never_refreshed" })], false)).toBe("behind");
  // A guide that only ever failed was not read, and one that stopped working may hold the listings.
  expect(guideAdvice([guide({}), failing], false)).toEqual({ trouble: failing });
  const stopped = { ...failing, last_success_at: at };
  expect(guideAdvice([stopped], true)).toEqual({ trouble: stopped });
  const held = guide({ status: "held" });
  expect(guideAdvice([held], false)).toEqual({ trouble: held });
  // A first failure it retries by itself changes nothing it was read for.
  const once = { status: "failed", consecutive_failures: 1, next_retry_at: at } as const;
  expect(guideAdvice([guide({ ...once, last_success_at: at })], false)).toBe("read");
  expect(guideAdvice([guide(once)], false)).toBe("behind");
});

it("knows a file that was added before, however its path is typed", () => {
  const added = [{ name: "File", address_file: "lists/home.m3u" }];
  const find = (mode: "url" | "file", value: string) => sourceOfFile({ mode, value }, added)?.name;
  expect(find("file", " ./lists/home.m3u ")).toBe("File");
  expect(find("file", "lists/other.m3u")).toBeUndefined();
  expect(find("url", "lists/home.m3u")).toBeUndefined();
});

it("sends the sources of a guide only when they changed, whatever their order", () => {
  const keep = emptyAddress("keep");
  const guide = (over: Partial<AdminTvGuideSource>) =>
    ({ name: "Guide", refresh_interval_seconds: 0, ...over }) as AdminTvGuideSource;
  const patch = (stored: AdminTvGuideSource, scope: string[] | null) =>
    guideSourcePatch({ ...guideSourceDetailsOf(stored), scope }, stored, keep);

  const two = guide({ scope: "sources", source_ids: ["10", "9"] });
  expect(patch(two, ["9", "10"])).toEqual({});
  expect(patch(two, ["9"])).toEqual({ scope: "sources", source_ids: ["9"] });
  // Ids go with "sources" alone.
  expect(patch(two, null)).toEqual({ scope: "all" });
  // Every source it had was deleted, or the server knows no scope: nothing to say.
  expect(patch(guide({ scope: "sources", source_ids: [] }), [])).toEqual({});
  expect(patch(guide({}), null)).toEqual({});
});
