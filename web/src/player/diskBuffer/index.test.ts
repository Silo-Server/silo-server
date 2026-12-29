import type {
  FragmentLoaderContext,
  HlsConfig,
  LoaderCallbacks,
  LoaderConfiguration,
} from "hls.js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { DiskBuffer } from ".";
import type { SegmentStore } from "./segmentStore";

const MIB = 2 ** 20;
let store: SegmentStore;
let opened: Promise<void>;
vi.mock("./segmentStore", () => ({
  openSegmentStore: async () => {
    await opened;
    return store;
  },
}));

/** A stream of ten-second segments; hls.js holds enough for downloads to start. */
function stream(count: number) {
  const fragments = Array.from({ length: count }, (_, sn) => ({
    type: "main",
    level: 0,
    sn,
    url: `https://silo.test/${sn}.m4s`,
    start: sn * 10,
    duration: 10,
  }));
  const hls = {
    config: { maxBufferLength: 120, maxMaxBufferLength: 120, backBufferLength: Infinity },
    mainForwardBufferInfo: { len: 60 },
    bufferedToEnd: false,
    levels: [{ details: { fragments } }],
    currentLevel: 0,
  };
  return { fragments, hls };
}

/** hls.js's own loader; each load is one request to the server. */
const networkLoads: string[] = [];
const streamEndHeaders = { "X-Silo-Stream-End": "1" };
const streamEndDetails = {
  getResponseHeader: (name: string) => new Headers(streamEndHeaders).get(name),
};
let networkDetails: typeof streamEndDetails | null;
class NetworkLoader {
  stats = { loading: {} };
  load(
    context: { url: string },
    _: unknown,
    callbacks: { onSuccess: (...args: unknown[]) => void },
  ) {
    networkLoads.push(context.url);
    callbacks.onSuccess({ data: new ArrayBuffer(10 * MIB) }, this.stats, context, networkDetails);
  }
  abort() {}
  destroy() {}
}

function start(limitBytes: number, segments: number) {
  const { fragments, hls } = stream(segments);
  const buffer = new DiskBuffer(limitBytes);
  const video = { currentTime: 0, playbackRate: 1 } as HTMLVideoElement;
  const attach = () =>
    buffer.attach({
      hls: hls as never,
      video,
      maxAheadSeconds: Infinity,
      onChange: () => {},
      onDownload: () => {},
    });
  attach();
  const Loader = buffer.fragmentLoader();
  const load = (sn: number) => {
    const onSuccess = vi.fn();
    const loader = new Loader({ loader: NetworkLoader } as unknown as HlsConfig);
    loader.load(
      { url: fragments[sn]!.url, frag: fragments[sn] } as unknown as FragmentLoaderContext,
      {} as LoaderConfiguration,
      { onSuccess } as unknown as LoaderCallbacks<FragmentLoaderContext>,
    );
    return onSuccess;
  };
  return { attach, buffer, hls, load, video };
}

describe("DiskBuffer", () => {
  let puts: ArrayBuffer[];
  beforeEach(() => {
    vi.useFakeTimers();
    networkLoads.length = 0;
    networkDetails = null;
    opened = Promise.resolve();
    puts = [];
    store = {
      put: async (_, data) => void puts.push(data),
      get: async () => new ArrayBuffer(1),
      delete: async () => {},
      destroy: () => {},
    };
  });
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("passes the stream-end marker through on every foreground load", async () => {
    networkDetails = streamEndDetails;
    const { buffer, hls, load } = start(500 * MIB, 1);
    hls.mainForwardBufferInfo.len = 0;
    try {
      await vi.advanceTimersByTimeAsync(10);
      for (let n = 0; n < 2; n++) {
        const onSuccess = load(0);
        await vi.advanceTimersByTimeAsync(10);
        expect(onSuccess.mock.calls[0]?.[3]).toBe(streamEndDetails);
      }
      expect(networkLoads).toHaveLength(2);
      expect(puts).toHaveLength(0);
    } finally {
      buffer.destroy();
    }
  });

  it.each([
    { state: "completed", delay: 0 },
    { state: "in-flight", delay: 20 },
  ])("passes the stream-end marker through after $state prefetch", async ({ delay }) => {
    networkDetails = streamEndDetails;
    const fetch = vi.fn(async () => {
      await new Promise((resolve) => setTimeout(resolve, delay));
      return new Response(new ArrayBuffer(1), { headers: streamEndHeaders });
    });
    vi.stubGlobal("fetch", fetch);
    const { buffer, load } = start(500 * MIB, 1);
    try {
      await vi.advanceTimersByTimeAsync(10);
      expect(fetch).toHaveBeenCalledOnce();
      const onSuccess = load(0);
      await vi.advanceTimersByTimeAsync(20);
      expect(onSuccess.mock.calls[0]?.[3]).toBe(streamEndDetails);
      expect(networkLoads).toHaveLength(1);
      expect(puts).toHaveLength(0);
    } finally {
      buffer.destroy();
    }
  });

  it("skips a marked segment and resumes prefetch on the next idle check after a backward seek", async () => {
    const startUrl = "https://silo.test/0.m4s";
    const endUrl = "https://silo.test/1.m4s";
    const fetch = vi
      .fn(
        async (url: string) =>
          new Response(new ArrayBuffer(1), {
            headers: url === endUrl ? streamEndHeaders : undefined,
          }),
      )
      .mockResolvedValueOnce(new Response(null, { status: 503 }));
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    vi.stubGlobal("fetch", fetch);
    const { buffer, video } = start(500 * MIB, 2);
    video.currentTime = 10;
    try {
      await vi.advanceTimersByTimeAsync(2_010);
      expect(fetch.mock.calls).toEqual([
        [endUrl, expect.anything()],
        [endUrl, expect.anything()],
      ]);
      expect(puts).toHaveLength(0);

      video.currentTime = 0;
      await vi.advanceTimersByTimeAsync(1_000);
      expect(fetch).toHaveBeenLastCalledWith(startUrl, expect.anything());
      expect(puts).toHaveLength(1);

      await vi.advanceTimersByTimeAsync(30_000);
      expect(fetch).toHaveBeenCalledTimes(3);
    } finally {
      buffer.destroy();
      warn.mockRestore();
    }
  });

  it("ignores a marked prefetch response that arrives after detaching", async () => {
    const fetch = vi
      .fn(async () => new Response(new ArrayBuffer(1)))
      .mockImplementationOnce(async () => {
        await new Promise((resolve) => setTimeout(resolve, 20));
        return new Response(new ArrayBuffer(1), { headers: streamEndHeaders });
      })
      .mockResolvedValueOnce(new Response(null, { status: 503 }));
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    vi.stubGlobal("fetch", fetch);
    const { attach, buffer, video } = start(500 * MIB, 1);
    try {
      await vi.advanceTimersByTimeAsync(10);
      expect(fetch).toHaveBeenCalledOnce();
      buffer.detach();
      video.currentTime = 10;
      attach();
      await vi.advanceTimersByTimeAsync(30);

      video.currentTime = 0;
      await vi.advanceTimersByTimeAsync(1_000);
      expect(fetch).toHaveBeenCalledTimes(2);
      await vi.advanceTimersByTimeAsync(2_000);
      expect(fetch).toHaveBeenCalledTimes(3);
      expect(puts).toHaveLength(1);
    } finally {
      buffer.destroy();
      warn.mockRestore();
    }
  });

  it("lets hls.js ask the server when a download it waits on stalls", async () => {
    vi.stubGlobal("fetch", () => new Promise(() => {}));
    const { buffer, load } = start(500 * MIB, 3);
    await vi.advanceTimersByTimeAsync(10);

    const onSuccess = load(0);
    await vi.advanceTimersByTimeAsync(5_000);
    expect(networkLoads).toEqual([]);
    await vi.advanceTimersByTimeAsync(10_000);
    expect(networkLoads).toEqual(["https://silo.test/0.m4s"]);
    expect(onSuccess).toHaveBeenCalledOnce();
    buffer.destroy();
  });

  it("downloads a segment that does not fit only once", async () => {
    const sizes = [20 * MIB, 20 * MIB, 40 * MIB];
    const fetched: string[] = [];
    vi.stubGlobal("fetch", async (url: string) => {
      fetched.push(url);
      return new Response(new ArrayBuffer(sizes[fetched.length - 1] ?? 40 * MIB));
    });
    const { buffer } = start(70 * MIB, 3);
    await vi.advanceTimersByTimeAsync(20_000);
    expect(fetched).toEqual([0, 1, 2].map((sn) => `https://silo.test/${sn}.m4s`));
    buffer.destroy();
  });

  it("skips segments rather than hold them in memory behind a slow disk", async () => {
    let held = 0;
    store.put = (_, data) => {
      held += data.byteLength;
      return new Promise(() => {});
    };
    const slice = vi.spyOn(ArrayBuffer.prototype, "slice");
    vi.stubGlobal("fetch", () => new Promise(() => {}));
    const { buffer, hls, load } = start(500 * MIB, 20);
    hls.mainForwardBufferInfo.len = 0;
    await vi.advanceTimersByTimeAsync(10);
    for (let sn = 0; sn < 20; sn++) load(sn);
    await vi.advanceTimersByTimeAsync(10);
    expect(networkLoads).toHaveLength(20);
    expect(held).toBe(10 * MIB);
    expect(slice).toHaveBeenCalledTimes(6);
    slice.mockRestore();
    buffer.destroy();
  });

  it("frees that memory once written, though hls.js has taken the buffers", async () => {
    vi.stubGlobal("fetch", () => new Promise(() => {}));
    const { buffer, hls, load } = start(500 * MIB, 20);
    hls.mainForwardBufferInfo.len = 0;
    await vi.advanceTimersByTimeAsync(10);
    for (let sn = 0; sn < 20; sn++) {
      const { data } = load(sn).mock.calls[0]![0] as { data: ArrayBuffer };
      structuredClone(data, { transfer: [data] });
      await vi.advanceTimersByTimeAsync(10);
    }
    expect(puts).toHaveLength(20);
    buffer.destroy();
  });

  it("does not fetch a segment again while the disk is still taking it", async () => {
    store.put = () => new Promise(() => {});
    const fetch = vi.fn(async () => new Response(new ArrayBuffer(10 * MIB)));
    vi.stubGlobal("fetch", fetch);
    const { buffer, attach } = start(500 * MIB, 1);
    await vi.advanceTimersByTimeAsync(10);
    for (let n = 0; n < 5; n++) {
      buffer.detach();
      attach();
      await vi.advanceTimersByTimeAsync(2_000);
    }
    expect(fetch).toHaveBeenCalledOnce();
    buffer.destroy();
  });

  it("holds no more than its share of memory for downloads, and still takes a huge segment", async () => {
    let settle = () => {};
    store.put = () => new Promise((resolve) => (settle = resolve));
    const fetch = vi.fn(async () => new Response(new ArrayBuffer(10 * MIB)));
    vi.stubGlobal("fetch", fetch);
    const { buffer, attach } = start(500 * MIB, 20);
    for (let n = 0; n < 12; n++) {
      await vi.advanceTimersByTimeAsync(2_000);
      buffer.detach();
      attach();
    }
    expect(fetch).toHaveBeenCalledTimes(6);
    settle();
    buffer.destroy();

    store.put = async () => {};
    fetch.mockClear();
    fetch.mockResolvedValueOnce(new Response(new ArrayBuffer(65 * MIB)));
    const huge = start(500 * MIB, 3);
    await vi.advanceTimersByTimeAsync(5_000);
    expect(fetch).toHaveBeenCalledTimes(3);
    huge.buffer.destroy();
  });

  it("deletes what it holds when cleared, and leaves loading to the server", async () => {
    const destroyed = vi.spyOn(store, "destroy");
    const fetch = vi.fn(async () => new Response(new ArrayBuffer(MIB)));
    vi.stubGlobal("fetch", fetch);
    const { buffer, hls, load } = start(500 * MIB, 2);
    await vi.advanceTimersByTimeAsync(5_000);
    expect(fetch).toHaveBeenCalledTimes(2);

    expect(buffer.holds(1)).toBe(true);
    expect(buffer.holds(10_000)).toBe(false);

    buffer.clear();
    expect(buffer.holds(1)).toBe(false);
    expect(destroyed).toHaveBeenCalledOnce();
    expect(hls.config.maxBufferLength).toBe(120);
    load(0);
    await vi.advanceTimersByTimeAsync(5_000);
    expect(networkLoads).toHaveLength(1);
    expect(fetch).toHaveBeenCalledTimes(2);
    buffer.destroy();
  });

  it("stays off when cleared before the browser has opened its storage", async () => {
    let open = () => {};
    opened = new Promise((resolve) => (open = resolve));
    const destroyed = vi.spyOn(store, "destroy");
    const fetch = vi.fn();
    vi.stubGlobal("fetch", fetch);
    const { buffer, hls } = start(500 * MIB, 2);
    await vi.advanceTimersByTimeAsync(10);
    buffer.clear();
    open();
    await vi.advanceTimersByTimeAsync(5_000);
    expect(destroyed).toHaveBeenCalledOnce();
    expect(hls.config.maxBufferLength).toBe(120);
    expect(fetch).not.toHaveBeenCalled();
    buffer.destroy();
  });

  it("gives hls.js its buffer back when the browser stores nothing", async () => {
    vi.spyOn(console, "warn").mockImplementation(() => {});
    store.put = async () => {
      throw new DOMException("full", "QuotaExceededError");
    };
    const fetch = vi.fn(async () => new Response(new ArrayBuffer(MIB)));
    vi.stubGlobal("fetch", fetch);
    const { buffer, hls } = start(500 * MIB, 3);
    await vi.advanceTimersByTimeAsync(20_000);
    expect(fetch).toHaveBeenCalledOnce();
    expect(hls.config.maxBufferLength).toBe(120);
    buffer.destroy();
  });
});
