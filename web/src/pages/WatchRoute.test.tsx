import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";

import type { FileVersion, Profile, WatchDetail } from "@/api/types";
import { createAppIntl, setAppIntl, type Messages } from "@/i18n";
import {
  buildPrePlaySubtitleCandidates,
  resolveAutoSubtitleSelection,
} from "./ItemDetail/components/prePlaySelection";
import pseudo from "@/locales/en-XA.json";
import {
  WatchPlaybackControllerContext,
  type WatchPlaybackControllerValue,
} from "@/playback/watchPlaybackContext";

import WatchRoute from "./WatchRoute";
import {
  createWatchRouteRequest,
  buildWatchHref,
  buildWatchPageProps,
  buildWatchRouteRequest,
  parseWatchHref,
} from "./watchRouteHelpers";

const profile = {
  id: "profile-1",
  name: "Main",
  avatar: "avatar-1",
  has_pin: false,
  is_child: false,
  is_primary: true,
  max_content_rating: "pg-13",
  quality_preference: "auto",
  language: "en",
  subtitle_language: "fr",
  subtitle_mode: "off",
  show_forced_subtitles: false,
  auto_skip_intro: false,
  auto_skip_credits: false,
  library_restrictions_enabled: false,
  allowed_library_ids: null,
  max_playback_quality: "4k",
  created_at: "2026-03-23T00:00:00Z",
  updated_at: "2026-03-23T00:00:00Z",
} satisfies Profile;

function makeRequest(search = "") {
  return buildWatchRouteRequest("movie-1", new URLSearchParams(search));
}

function makeWatchDetail(overrides: Partial<WatchDetail> = {}): WatchDetail {
  return {
    content_id: "movie-1",
    type: "movie",
    title: "Spirited Away",
    overview: "Overview",
    versions: [],
    subtitles: [],
    intro: null,
    credits: null,
    ...overrides,
  };
}

describe("buildWatchRouteRequest", () => {
  it("reads the start of a jump from t and keeps it in the href and the request key", () => {
    const jump = makeRequest("fileId=42&t=88.4");

    expect(jump.startSeconds).toBe(88.4);
    expect(buildWatchHref(jump)).toBe("/watch/movie-1?fileId=42&t=88.4");
    // A second jump in the same file must restart the request.
    expect(jump.requestKey).not.toBe(makeRequest("fileId=42&t=120").requestKey);
    expect(jump.requestKey).not.toBe(makeRequest("fileId=42").requestKey);
  });

  it("reads the line a jump was started for from line, and keeps it in the href and the request key", () => {
    const jump = makeRequest("fileId=42&t=88.4&line=90.4");

    expect(jump.lineSeconds).toBe(90.4);
    expect(buildWatchHref(jump)).toBe("/watch/movie-1?fileId=42&t=88.4&line=90.4");
    // The same start for another line is another request.
    expect(jump.requestKey).not.toBe(makeRequest("fileId=42&t=88.4&line=91").requestKey);
    expect(jump.requestKey).not.toBe(makeRequest("fileId=42&t=88.4").requestKey);
    // Plain jumps and plain plays name no line.
    expect(makeRequest("fileId=42&t=88.4").lineSeconds).toBeUndefined();
    expect(buildWatchHref(makeRequest("fileId=42&t=88.4"))).toBe("/watch/movie-1?fileId=42&t=88.4");
    for (const bad of ["-5", "soon", ""]) {
      expect(makeRequest(`t=88.4&line=${bad}`).lineSeconds).toBeUndefined();
    }
  });

  it("keeps a jump to the very start and ignores a start that is not a time", () => {
    expect(makeRequest("t=0").startSeconds).toBe(0);
    expect(buildWatchHref(makeRequest("t=0"))).toBe("/watch/movie-1?t=0");
    expect(makeRequest("t=-5").startSeconds).toBeUndefined();
    expect(makeRequest("t=soon").startSeconds).toBeUndefined();
    expect(makeRequest("t=").startSeconds).toBeUndefined();
  });
});

describe("WatchRoute", () => {
  afterEach(cleanup);

  it("hands the player the same request a jump started, start and line included", () => {
    const syncRouteRequest = vi.fn();
    const controller = {
      syncRouteRequest,
      handleRouteExit: vi.fn(),
    } as unknown as WatchPlaybackControllerValue;

    render(
      <WatchPlaybackControllerContext.Provider value={controller}>
        <MemoryRouter initialEntries={["/watch/movie-1?fileId=42&t=88.4&line=90.4"]}>
          <Routes>
            <Route path="/watch/:id" element={<WatchRoute />} />
          </Routes>
        </MemoryRouter>
      </WatchPlaybackControllerContext.Provider>,
    );

    const started = createWatchRouteRequest({
      contentId: "movie-1",
      fileId: 42,
      startSeconds: 88.4,
      lineSeconds: 90.4,
    });
    expect(syncRouteRequest).toHaveBeenCalledTimes(1);
    expect(syncRouteRequest.mock.calls[0]?.[0]).toMatchObject({
      startSeconds: 88.4,
      lineSeconds: 90.4,
    });
    expect(syncRouteRequest.mock.calls[0]?.[0].requestKey).toBe(started.requestKey);
  });
});

describe("buildWatchPageProps", () => {
  /** CD1 (file 11) and CD2 (file 21), and the same movie as one file (31). */
  function splitDetail(lastFileId?: number) {
    const version = (file_id: number) => ({ file_id, resolution: "1080p" }) as FileVersion;
    return makeWatchDetail({
      versions: [11, 21, 31].map(version),
      playback_variants: [
        {
          variant_id: "parts",
          part_count: 2,
          parts: [
            { part_index: 1, total_duration: 120, versions: [version(11)] },
            { part_index: 2, total_duration: 120, versions: [version(21)] },
          ],
        },
        {
          variant_id: "single",
          part_count: 1,
          parts: [{ part_index: 1, total_duration: 240, versions: [version(31)] }],
        },
      ],
      user_data: {
        played: true,
        is_in_progress: true,
        position_seconds: 155,
        duration_seconds: 240,
        last_file_id: lastFileId,
      },
    });
  }

  it.each([
    ["leaves a part to the server", "fileId=11", 21, 0, false],
    ["leaves the last played part to the server", "", 21, 0, false],
    ["resumes a single file at the saved position", "fileId=31", 21, 155, false],
  ] as const)("%s", (_name, query, lastFileId, initialPosition, forceInitialPosition) => {
    const props = buildWatchPageProps({
      request: makeRequest(query),
      item: splitDetail(lastFileId),
      currentProfile: profile,
    });
    expect(props).toMatchObject({ initialPosition, forceInitialPosition });
  });

  it.each([
    ["with nothing saved", "", 0, 11],
    ["resuming without a file", "", 155, undefined],
    ["restarting a file the viewer named", "restart=1&fileId=21", 155, 21],
  ] as const)("opens the first part when %s", (_name, query, saved, fileId) => {
    const item = splitDetail(21);
    item.user_data!.position_seconds = saved;
    const props = buildWatchPageProps({
      request: makeRequest(query),
      item,
      currentProfile: profile,
    });
    expect(props.fileId).toBe(fileId);
  });

  // The player refreshes the detail its page reads, whichever file it starts.
  it.each([
    ["the last played single file", "restart=1", 31, undefined, undefined],
    ["the first part", "restart=1", 21, 11, undefined],
    ["a file the viewer named", "restart=1&fileId=21", 11, 21, 21],
  ] as const)(
    "keys its refreshes by the page's file when starting %s",
    (_name, query, last, fileId, detailFileId) => {
      const props = buildWatchPageProps({
        request: makeRequest(query),
        item: splitDetail(last),
        currentProfile: profile,
      });
      expect(props).toMatchObject({ fileId, detailFileId });
    },
  );

  it("starts the next part at zero on handoff and resumes it after reload", () => {
    const request = createWatchRouteRequest({
      contentId: "movie-1",
      fileId: 21,
      startNextPart: true,
    });
    const item = splitDetail(11);
    expect(buildWatchPageProps({ request, item, currentProfile: profile })).toMatchObject({
      fileId: 21,
      initialPosition: 0,
      forceInitialPosition: true,
    });
    const reloaded = parseWatchHref(buildWatchHref(request))!;
    expect(reloaded.requestKey).toBe(request.requestKey);
    expect(buildWatchPageProps({ request: reloaded, item, currentProfile: profile })).toMatchObject(
      { fileId: 21, forceInitialPosition: false },
    );
  });

  it("prefers effective subtitle defaults from watch detail over raw profile values", () => {
    const props = buildWatchPageProps({
      request: makeRequest(),
      item: makeWatchDetail({
        effective_subtitle_language: "en",
        effective_subtitle_mode: "always",
        effective_show_forced_subtitles: true,
      }),
      currentProfile: profile,
    });

    expect(props).toMatchObject({
      preferredSubtitleLanguage: "en",
      subtitleMode: "always",
      showForcedSubtitles: true,
    });
  });

  it("starts on the fallback subtitle language the item page shows before Play", () => {
    const version = {
      file_id: 7,
      resolution: "1080p",
      codec_video: "h264",
      codec_audio: "aac",
      hdr: false,
      container: "mkv",
      file_size: 1,
      duration: 1,
      bitrate: 1,
      audio_tracks: [{ language: "ko", codec: "aac", channels: 2, default: true }],
      subtitle_tracks: [
        { index: 2, language: "ko", codec: "subrip" },
        { index: 3, language: "en", codec: "subrip", title: "Plain" },
        // Listed first on the item page, but playback starts the one above.
        { index: 4, language: "en", codec: "ass", title: "A styled", default: true },
      ],
    } as FileVersion;
    const item = makeWatchDetail({
      versions: [version],
      effective_subtitle_mode: "auto",
      effective_subtitle_language: "nl",
      effective_subtitle_fallback_language: "en",
    });
    const props = buildWatchPageProps({ request: makeRequest(), item, currentProfile: profile });
    const shown = resolveAutoSubtitleSelection({
      candidates: buildPrePlaySubtitleCandidates(version.subtitle_tracks, []).all,
      preferredSubtitleLanguage: item.effective_subtitle_language,
      fallbackSubtitleLanguage: item.effective_subtitle_fallback_language,
      subtitleMode: "auto",
      audioLanguage: "ko",
    });

    expect(shown?.selection.track_index).toBe(3);
    expect(props.fallbackSubtitleLanguage).toBe("en");
    expect(props.initialSubtitleTrackIndexByFileId).toEqual({ 7: 1 });
  });

  it("prefers item-specific resume hints over effective series version hints", () => {
    const props = buildWatchPageProps({
      request: makeRequest(),
      item: makeWatchDetail({
        effective_version_resolution: "1080p",
        effective_version_hdr: false,
        effective_version_codec_video: "h264",
        user_data: {
          played: false,
          is_in_progress: true,
          position_seconds: 120,
          duration_seconds: 3600,
          last_file_id: 77,
          last_resolution: "2160p",
          last_hdr: true,
          last_codec_video: "hevc",
        },
      }),
      currentProfile: profile,
    });

    expect(props).toMatchObject({
      resumeHints: {
        lastFileId: 77,
        lastResolution: "2160p",
        lastHDR: true,
        lastCodecVideo: "hevc",
      },
    });
  });

  it("forces a session-scoped restart when restart=1 is present", () => {
    const props = buildWatchPageProps({
      request: makeRequest("restart=1"),
      item: makeWatchDetail({
        user_data: {
          played: false,
          is_in_progress: true,
          position_seconds: 480,
          duration_seconds: 3600,
        },
      }),
      currentProfile: profile,
    });

    expect(props).toMatchObject({
      initialPosition: 0,
      forceInitialPosition: true,
    });
  });

  it("hands the player the line a jump was started for, and no line for any other start", () => {
    const item = makeWatchDetail();
    const jump = buildWatchPageProps({
      request: makeRequest("fileId=42&t=88.4&line=90.4"),
      item,
      currentProfile: profile,
    });
    const plain = buildWatchPageProps({
      request: makeRequest("fileId=42&t=88.4"),
      item,
      currentProfile: profile,
    });

    expect(jump).toMatchObject({ initialPosition: 88.4, lineSeconds: 90.4 });
    expect(plain.lineSeconds).toBeUndefined();
  });

  it.each([88.4, 0])(
    "starts a jump to %s seconds there even when the title has a saved resume point",
    (startSeconds) => {
      const props = buildWatchPageProps({
        request: makeRequest(`fileId=42&t=${startSeconds}`),
        item: makeWatchDetail({
          user_data: {
            played: false,
            is_in_progress: true,
            position_seconds: 480,
            duration_seconds: 3600,
          },
        }),
        currentProfile: profile,
      });

      expect(props).toMatchObject({
        initialPosition: startSeconds,
        forceInitialPosition: true,
      });
    },
  );
});

describe("initial subtitle track", () => {
  afterEach(() => setAppIntl(createAppIntl("en", {})));

  it("matches a saved track signature by its stored label in any interface language", () => {
    // A translated interface: the pseudo-locale changes every message.
    setAppIntl(createAppIntl("en-XA", pseudo as unknown as Messages));
    const untitled = { codec: "subrip", external: false };
    const version = {
      file_id: 7,
      resolution: "1080p",
      codec_video: "h264",
      codec_audio: "aac",
      hdr: false,
      container: "mkv",
      file_size: 1,
      duration: 1,
      bitrate: 1,
      subtitle_tracks: [untitled, untitled],
    } satisfies FileVersion;
    const props = buildWatchPageProps({
      request: makeRequest(),
      item: makeWatchDetail({
        versions: [version],
        effective_subtitle_mode: "always",
        effective_subtitle_language: "",
        // Item pages and other clients store this label in English.
        effective_subtitle_track_signature: {
          source: "embedded",
          language: "unknown",
          codec: "subrip",
          label: "Subtitle 2",
        },
      }),
      currentProfile: profile,
    });

    const restored = resolveAutoSubtitleSelection({
      candidates: buildPrePlaySubtitleCandidates(version.subtitle_tracks, []).all,
      preferredSubtitleTrackSignature: props.preferredSubtitleTrackSignature,
      subtitleMode: props.subtitleMode,
    });
    expect(restored?.index).toBe(1);
    expect(props.initialSubtitleTrackIndexByFileId).toEqual({ 7: 1 });
  });

  // Auto adds English subtitles only to other audio.
  function plannedSubtitles(audioTrackIndex: number, versions: Partial<FileVersion>[]) {
    return buildWatchPageProps({
      request: { ...makeRequest("fileId=7"), audioTrackIndex },
      item: makeWatchDetail({
        versions: versions.map((version, index) => ({
          file_id: 7 + index,
          resolution: "1080p",
          codec_video: "h264",
          codec_audio: "aac",
          hdr: false,
          container: "mkv",
          file_size: 1,
          duration: 1,
          bitrate: 1,
          subtitle_tracks: [{ language: "en", codec: "subrip", external: false }],
          ...version,
        })),
        effective_subtitle_mode: "auto",
        effective_subtitle_language: "en",
      }),
      currentProfile: profile,
    }).initialSubtitleTrackIndexByFileId;
  }
  const english = { language: "en", codec: "aac" };
  const spanish = { language: "es", codec: "aac" };

  it("plans subtitles for a picked audio language on every version", () => {
    // Each file's resolved track was read before the pick.
    const planned = plannedSubtitles(1, [
      { audio_tracks: [spanish, english], effective_audio_track_index: 0 },
      { audio_tracks: [english, spanish], effective_audio_track_index: 1 },
    ]);

    expect(planned).toEqual({});
  });

  it("plans subtitles for another version whose picked language cannot play", () => {
    // The server skips the English track, whose codec alone is unknown.
    const planned = plannedSubtitles(1, [
      { audio_tracks: [spanish, english], effective_audio_track_index: 0 },
      { audio_tracks: [spanish, { language: "en" }], effective_audio_track_index: 0 },
    ]);

    expect(planned).toEqual({ 8: 0 });
  });

  it("does not take the title's language for that of an untagged pick", () => {
    const planned = plannedSubtitles(0, [
      {
        audio_tracks: [{ codec: "aac" }, { codec: "ac3" }],
        effective_audio_track_index: 0,
        effective_audio_language: "en",
      },
      { audio_tracks: [english, { codec: "aac" }], effective_audio_track_index: 0 },
    ]);

    expect(planned).toEqual({ 8: 0 });
  });
});
