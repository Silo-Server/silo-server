import { afterEach, describe, expect, it } from "vitest";

import type { FileVersion, Profile, WatchDetail } from "@/api/types";
import { createAppIntl, setAppIntl, type Messages } from "@/i18n";
import {
  buildPrePlaySubtitleCandidates,
  resolveAutoSubtitleSelection,
} from "./ItemDetail/components/prePlaySelection";
import pseudo from "@/locales/en-XA.json";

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
    ["leaves an unknown file to the server", "", 999, 0, false],
    ["starts over at zero", "fileId=11&restart=1", 21, 0, true],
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
    ["restarting without a file", "restart=1", 155, 11],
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
});
