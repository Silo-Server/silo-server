import { afterEach, describe, expect, it } from "vitest";

import type { FileVersion, Profile, WatchDetail } from "@/api/types";
import { createAppIntl, setAppIntl, type Messages } from "@/i18n";
import {
  buildPrePlaySubtitleCandidates,
  resolveAutoSubtitleSelection,
} from "./ItemDetail/components/prePlaySelection";
import pseudo from "@/locales/en-XA.json";

import { buildWatchPageProps, buildWatchRouteRequest } from "./watchRouteHelpers";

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
