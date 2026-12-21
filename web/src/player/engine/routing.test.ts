import { describe, expect, it } from "vitest";
import { fixturePlanV3 } from "../protocol-v3.fixtures";
import type { PlanV3 } from "../protocol-v3";
import type { EngineCapabilities } from "./capabilities";
import {
  pageOriginProtocol,
  resolveOriginalPlaybackRoute,
  type NativeOriginalSupport,
} from "./routing";

const native: NativeOriginalSupport = {
  containers: ["mp4", "mkv"],
  videoCodecs: ["h264", "av1", "vp9"],
  audioCodecs: ["aac", "opus", "flac"],
};

const engine: EngineCapabilities = {
  containers: ["mkv", "mp4"],
  videoCodecs: ["h264", "hevc", "av1", "vp9"],
  audioCodecs: ["aac", "opus", "flac", "ac3", "eac3", "dts", "truehd", "mlp"],
  hdr: true,
  hdrVideoCodecs: ["hevc", "av1", "vp9"],
};

function originalPlan(overrides: {
  source?: Partial<PlanV3["source"]>;
  recipe?: Partial<PlanV3["effective_recipe"]>;
  audioIndex?: number;
}): PlanV3 {
  const base = fixturePlanV3();
  return {
    ...base,
    delivery: "original_http",
    stream: { ...base.stream, protocol: "http_progressive", container: "mkv", headers: {} },
    timeline: { ...base.timeline, player_start_seconds: 42 },
    selected_tracks:
      overrides.audioIndex === undefined
        ? base.selected_tracks
        : { audio: { id: `file:1:audio:${overrides.audioIndex}`, index: overrides.audioIndex } },
    effective_recipe: { video_codec: "h264", audio_codec: "aac", ...overrides.recipe },
    source: {
      ...base.source,
      container: "mkv",
      video_codec: "h264",
      audio_codec: "aac",
      dynamic_range: "sdr",
      width: 1920,
      height: 1080,
      duration_seconds: 3600,
      ...overrides.source,
    },
  };
}

describe("resolveOriginalPlaybackRoute", () => {
  it("checks H.264 High 10 even on SDR before choosing a player for the original", () => {
    const input = {
      plan: originalPlan({ source: { bit_depth: 10, video_profile: "High 10" } }),
      streamUrl: "/file",
      native: { ...native, h264High10: false },
      engine: { ...engine, hdrVideoCodecs: ["h264"] },
      audioTracks: [],
    };
    expect(resolveOriginalPlaybackRoute(input).kind).toBe("engine");
    expect(resolveOriginalPlaybackRoute({ ...input, engine }).kind).toBe("unsupported");
    input.native.h264High10 = true;
    expect(resolveOriginalPlaybackRoute(input).kind).toBe("native");
  });

  it("selects threads only for supported HEVC above the single-thread decoder's limits", () => {
    const route = (width: number, height: number, rate: number, gpu = true) =>
      resolveOriginalPlaybackRoute({
        plan: originalPlan({
          source: {
            video_codec: "hevc",
            width,
            height,
            frame_rate: rate,
            bit_depth: 10,
            video_profile: "Main 10",
          },
          recipe: { video_codec: "hevc" },
        }),
        streamUrl: "/file",
        native,
        engine: { ...engine, hdr: gpu, softwareHEVC: true, threadedHEVC: true },
        audioTracks: [],
      });
    expect(route(3840, 2160, 30)).toMatchObject({
      kind: "engine",
      source: { video: { softwareHEVC: true, threadedHEVC: true, hevcGPU: "sao" } },
    });
    const noGPU = route(3840, 2160, 30, false);
    expect(noGPU).toMatchObject({ kind: "engine", source: { video: { threadedHEVC: true } } });
    if (noGPU.kind === "engine") expect(noGPU.source.video.hevcGPU).toBeUndefined();
    expect(route(1920, 1080, 24)).toMatchObject({
      kind: "engine",
      source: { video: { threadedHEVC: false } },
    });
    expect(route(3840, 2160, 60).kind).toBe("unsupported");
    expect(route(4096, 2160, 24).kind).toBe("unsupported");
    expect(route(3840, 2160, 0).kind).toBe("unsupported");
  });

  it("retains native HEVC at 4K and only offloads bounded originals to software", () => {
    const plan = originalPlan({
      source: {
        video_codec: "hevc",
        width: 1920,
        height: 1080,
        frame_rate: 30,
        bit_depth: 10,
        video_profile: "Main 10",
      },
      recipe: { video_codec: "hevc" },
    });
    const input = {
      plan,
      streamUrl: "/file",
      native,
      engine: { ...engine, softwareHEVC: true },
      audioTracks: [],
    };
    expect(resolveOriginalPlaybackRoute(input)).toMatchObject({
      kind: "engine",
      source: { video: { softwareHEVC: true } },
    });
    plan.source.frame_rate = 60;
    expect(resolveOriginalPlaybackRoute(input).kind).toBe("unsupported");
    plan.source.width = 3840;
    plan.source.height = 2160;
    expect(
      resolveOriginalPlaybackRoute({ ...input, native: { ...native, videoCodecs: ["hevc"] } }).kind,
    ).toBe("native");
  });

  it("keeps a proven Dolby Vision base on the extended output without claiming native DV", () => {
    const plan = originalPlan({
      source: {
        video_codec: "hevc",
        dynamic_range: "dolby_vision",
        dolby_vision_profile: 8,
        dv_bl_compat_id: 4,
        dv_base_layer_proven: true,
      },
      recipe: { video_codec: "hevc" },
    });
    plan.decision_reason = "client_managed_dynamic_range";
    const input = {
      plan,
      streamUrl: "/file",
      native,
      engine: { ...engine, hdrOutput: true, hdrVideoCodecs: ["hevc"] },
      audioTracks: [],
    };
    expect(resolveOriginalPlaybackRoute(input)).toMatchObject({
      kind: "engine",
      source: { video: { output: "hdr", transfer: "hlg", stripDolbyVision: true } },
    });
    plan.source.dv_base_layer_proven = false;
    expect(resolveOriginalPlaybackRoute(input).kind).toBe("unsupported");
    plan.source.dv_base_layer_proven = true;
    plan.source.dolby_vision_profile = 5;
    expect(resolveOriginalPlaybackRoute(input).kind).toBe("unsupported");
  });

  it("never lets a claimed native DV presentation silently become a base-layer decode", () => {
    const plan = originalPlan({
      source: {
        container: "mp4",
        video_codec: "hevc",
        dynamic_range: "dolby_vision",
        dolby_vision_profile: 5,
        dv_bl_compat_id: 0,
      },
      recipe: { video_codec: "hevc" },
    });
    plan.claims.video.dolby_vision = true;
    const input = {
      plan,
      streamUrl: "/file",
      native: { ...native, videoCodecs: ["hevc"] },
      engine,
      audioTracks: [],
    };
    expect(resolveOriginalPlaybackRoute(input).kind).toBe("native");
    plan.source.dolby_vision_profile = 8;
    plan.source.dv_bl_compat_id = 1;
    plan.source.dv_base_layer_proven = true;
    plan.effective_recipe.audio_codec = "truehd";
    expect(resolveOriginalPlaybackRoute(input).kind).toBe("unsupported");
  });

  it("allows a proven ten-bit codec to resolve an unknown HDR transfer from the track", () => {
    const plan = originalPlan({
      source: { dynamic_range: "hdr_unknown" },
      recipe: { video_codec: "av1" },
    });
    const input = { plan, streamUrl: "/file", native, engine, audioTracks: [] };
    expect(
      resolveOriginalPlaybackRoute({ ...input, engine: { ...engine, hdrVideoCodecs: ["hevc"] } })
        .kind,
    ).toBe("unsupported");
    expect(resolveOriginalPlaybackRoute(input)).toMatchObject({
      kind: "engine",
      source: { video: { transferUnknown: true, output: "sdr" } },
    });
  });

  const NODE = "https://node.example.test/stream/direct/opaque";
  // The server names the stripe URL, and the engine uses it as given: no token
  // is ever added to it. A plan that names none is not striped.
  it.each([
    {
      name: "a media origin is used as given, with no login token",
      parallelRangeUrl: "https://media.example.test/api/v2/stream/s?st=x&seek=12.5",
      planUrl: "/stream/s?st=x&seek=12.5",
      streamUrl: "/api/v2/stream/s?st=x&seek=12.5&token=access",
      navigationProtocol: "h2",
      want: "https://media.example.test/api/v2/stream/s?st=x&seek=12.5",
    },
    {
      name: "a media origin whose URL new URL() rejects gives no stripe URL",
      parallelRangeUrl: "https://a<b.example/api/v2/stream/s?st=x",
      planUrl: "/stream/s?st=x",
      streamUrl: "/api/v2/stream/s?st=x&token=access",
      navigationProtocol: "http/1.1",
      want: undefined,
    },
    {
      name: "the plan's own stream is striped when the page came over HTTP/1.1",
      parallelRangeUrl: "/stream/s?st=x",
      planUrl: "/stream/s?st=x",
      streamUrl: "/api/v2/stream/s?st=x&token=access",
      navigationProtocol: "http/1.1",
      want: "/api/v2/stream/s?st=x&token=access",
    },
    {
      name: "the plan's own stream is not striped when the page came over HTTP/2",
      parallelRangeUrl: "/stream/s?st=x",
      planUrl: "/stream/s?st=x",
      streamUrl: "/api/v2/stream/s?st=x&token=access",
      navigationProtocol: "h2",
      want: undefined,
    },
    {
      name: "a proxy node's URL the server names is striped as issued, whatever the page's protocol",
      parallelRangeUrl: NODE,
      planUrl: NODE,
      streamUrl: NODE,
      navigationProtocol: "h2",
      want: NODE,
    },
    {
      name: "a plan without parallel_range_url is not striped",
      planUrl: "/stream/s?st=x",
      streamUrl: "/api/v2/stream/s?st=x&token=access",
      navigationProtocol: "http/1.1",
      want: undefined,
    },
  ])("$name", ({ parallelRangeUrl, planUrl, streamUrl, navigationProtocol, want }) => {
    const base = originalPlan({ recipe: { audio_codec: "truehd" } });
    const plan = {
      ...base,
      stream: {
        ...base.stream,
        url: planUrl,
        ...(parallelRangeUrl ? { parallel_range_url: parallelRangeUrl } : {}),
      },
    };
    const route = resolveOriginalPlaybackRoute({
      plan,
      streamUrl,
      navigationProtocol,
      native,
      engine,
      audioTracks: [],
    });
    if (route.kind !== "engine") throw new Error(`route is ${route.kind}, want engine`);
    expect(route.source.url).toBe(streamUrl);
    expect(route.source.parallelRangeUrl).toBe(want);
  });
});

describe("pageOriginProtocol", () => {
  const origin = "https://app.example.test";
  const same = (nextHopProtocol: string, startTime: number) => ({
    name: `${origin}/assets/app.js`,
    nextHopProtocol,
    startTime,
    redirectStart: 0,
  });
  // A same-origin URL that redirected, as a stored poster does to its signed storage URL: the name
  // is the requested URL and the protocol is the one of the host it ended on.
  const redirected = (nextHopProtocol: string, startTime: number) => ({
    name: `${origin}/api/v2/items/i/poster`,
    nextHopProtocol,
    startTime,
    redirectStart: startTime,
  });
  const cross = (nextHopProtocol: string, startTime: number) => ({
    name: "https://media.example.test/api/v2/stream/s",
    nextHopProtocol,
    startTime,
    redirectStart: 0,
  });

  it.each([
    // On a repeat load the navigation entry's protocol is empty.
    {
      name: "a repeat visit takes a same-origin resource",
      navigation: "",
      resources: [same("http/1.1", 10)],
      want: "http/1.1",
    },
    {
      name: "the newest same-origin resource wins",
      navigation: "",
      resources: [same("h2", 10), same("http/1.1", 20)],
      want: "http/1.1",
    },
    {
      name: "the newest wins regardless of list order",
      navigation: "",
      resources: [same("http/1.1", 20), same("h2", 10)],
      want: "http/1.1",
    },
    {
      name: "an empty protocol is skipped",
      navigation: "",
      resources: [same("http/1.1", 10), same("", 20)],
      want: "http/1.1",
    },
    {
      name: "a cross-origin resource is ignored",
      navigation: "",
      resources: [cross("http/1.1", 10)],
      want: "",
    },
    {
      name: "an unparsable name is skipped",
      navigation: "",
      resources: [
        { name: "not a url", nextHopProtocol: "http/1.1", startTime: 10, redirectStart: 0 },
      ],
      want: "",
    },
    {
      name: "the navigation protocol wins over a same-origin resource",
      navigation: "http/1.1",
      resources: [same("h2", 10)],
      want: "http/1.1",
    },
    {
      name: "a redirected same-origin resource is skipped for a direct one",
      navigation: "",
      resources: [same("http/1.1", 10), redirected("h2", 20)],
      want: "http/1.1",
    },
  ])("$name", ({ navigation, resources, want }) => {
    expect(pageOriginProtocol(navigation, resources, origin)).toBe(want);
  });
});
