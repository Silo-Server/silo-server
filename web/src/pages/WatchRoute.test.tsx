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
  parseWatchHref,
  buildWatchPageProps,
  buildWatchRouteRequest,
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
  it("parses file, library, and restart flags from the route search params", () => {
    expect(makeRequest("fileId=42&libraryId=7&restart=1")).toMatchObject({
      contentId: "movie-1",
      fileId: 42,
      libraryId: 7,
      restart: true,
    });
  });

  it("includes room credentials in the request key", () => {
    const first = makeRequest("room_id=room-1&room_token=token-a");
    const second = makeRequest("room_id=room-1&room_token=token-b");

    expect(first.requestKey).not.toBe(second.requestKey);
  });

  it("builds a watch href that preserves the active playback query params", () => {
    expect(buildWatchHref(makeRequest("fileId=42&libraryId=7&restart=1"))).toBe(
      "/watch/movie-1?fileId=42&libraryId=7&restart=1",
    );
    expect(buildWatchHref(makeRequest())).toBe("/watch/movie-1");
  });

  it("keeps a shuffle in the watch href and the request key", () => {
    const shuffled = makeRequest("shuffle=shuffle-1");

    expect(shuffled.shuffleId).toBe("shuffle-1");
    expect(buildWatchHref(shuffled)).toBe("/watch/movie-1?shuffle=shuffle-1");
    expect(shuffled.requestKey).not.toBe(makeRequest().requestKey);
  });
});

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

  it("falls back to the current profile subtitle defaults when watch detail has no override", () => {
    const props = buildWatchPageProps({
      request: makeRequest(),
      item: makeWatchDetail({
        versions: [
          {
            file_id: 7,
            resolution: "1080p",
            codec_video: "h264",
            codec_audio: "aac",
            hdr: false,
            container: "mkv",
            file_size: 1,
            duration: 120,
            bitrate: 8000,
            effective_audio_language: "ja",
          },
        ],
      }),
      currentProfile: profile,
    });

    expect(props).toMatchObject({
      preferredSubtitleLanguage: "fr",
      subtitleMode: "off",
      showForcedSubtitles: false,
      introSkipMode: "ask",
    });
    expect(props.versions[0]?.effective_audio_language).toBe("ja");
  });

  it("maps the legacy profile auto-skip preference onto the intro mode fallback", () => {
    const props = buildWatchPageProps({
      request: makeRequest(),
      item: makeWatchDetail(),
      currentProfile: { ...profile, auto_skip_intro: true },
    });

    expect(props.introSkipMode).toBe("always");
  });

  it("passes an explicit empty subtitle override through to the player", () => {
    const props = buildWatchPageProps({
      request: makeRequest(),
      item: makeWatchDetail({
        effective_subtitle_language: "",
        effective_subtitle_mode: "auto",
      }),
      currentProfile: profile,
    });

    expect(props).toMatchObject({
      preferredSubtitleLanguage: "",
      subtitleMode: "auto",
      showForcedSubtitles: false,
    });
  });

  it("falls back to effective version hints when there is no item-specific resume", () => {
    const props = buildWatchPageProps({
      request: makeRequest(),
      item: makeWatchDetail({
        effective_version_resolution: "1080p",
        effective_version_hdr: false,
        effective_version_codec_video: "h264",
      }),
      currentProfile: profile,
    });

    expect(props).toMatchObject({
      resumeHints: {
        lastResolution: "1080p",
        lastHDR: false,
        lastCodecVideo: "h264",
      },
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

  function splitDetail(position: number, lastFileId: number) {
    const versions = [11, 21].map(
      (file_id, i) =>
        ({
          file_id,
          audio_tracks: [
            { title: "Main", language: "en" },
            { title: "Commentary CD" + (i + 1), language: "en" },
          ],
        }) as FileVersion,
    );
    return makeWatchDetail({
      versions,
      playback_variants: [
        {
          variant_id: "movie",
          part_count: 2,
          parts: versions.map((v, i) => ({
            part_index: i + 1,
            total_duration: 120,
            versions: [v],
          })),
        },
      ],
      user_data: {
        played: true,
        is_in_progress: position > 0,
        position_seconds: position,
        duration_seconds: 240,
        last_file_id: lastFileId,
      },
    });
  }

  it.each([
    ["restart=1", 155, 11, 0],
    ["", 0, 11, 0],
    ["", 35, 11, 35],
    ["fileId=21", 35, 21, 0],
  ] as const)(
    "starts %s at the right part with %i seconds saved",
    (query, saved, fileId, initialPosition) => {
      const props = buildWatchPageProps({
        request: makeRequest(query),
        item: splitDetail(saved, 21),
        currentProfile: profile,
      });
      expect(props).toMatchObject({ fileId, initialPosition, forceInitialPosition: true });
    },
  );

  it("starts the next part at zero only on handoff and resumes it after reload", () => {
    const input = { contentId: "movie-1", fileId: 21, startNextPart: true };
    const request = createWatchRouteRequest(input);
    const item = splitDetail(155, 21);
    expect(buildWatchPageProps({ request, item, currentProfile: profile })).toMatchObject({
      fileId: 21,
      initialPosition: 0,
      forceInitialPosition: true,
    });
    const reloaded = parseWatchHref(buildWatchHref(request))!;
    expect(reloaded.requestKey).toBe(request.requestKey);
    expect(buildWatchPageProps({ request: reloaded, item, currentProfile: profile })).toMatchObject(
      {
        fileId: 21,
        initialPosition: 35,
      },
    );
  });

  it("resumes in the next part with the chosen commentary even when its title changes", () => {
    const props = buildWatchPageProps({
      request: { ...makeRequest("fileId=11"), audioTrackIndex: 1 },
      item: splitDetail(155, 11),
      currentProfile: profile,
    });
    expect(props).toMatchObject({
      fileId: 21,
      initialPosition: 35,
      forceInitialPosition: true,
      explicitAudioTrackIndex: 1,
    });
  });

  it("keeps the selected audio description when its codec changes", () => {
    const item = splitDetail(155, 11);
    const description = { title: "Audio Description", language: "en", codec: "aac", channels: 2 };
    item.versions[0]!.audio_tracks = [description];
    item.versions[1]!.audio_tracks = [
      { ...description, title: "Main" },
      { ...description, codec: "ac3" },
    ];
    const props = buildWatchPageProps({
      request: { ...makeRequest("fileId=11"), audioTrackIndex: 0 },
      item,
      currentProfile: profile,
    });
    expect(props).toMatchObject({ fileId: 21, explicitAudioTrackIndex: 1 });
  });

  it("leaves resume to the server when the last-played part is no longer listed", () => {
    const version = (file_id: number) => ({ file_id }) as FileVersion;
    const props = buildWatchPageProps({
      request: makeRequest(),
      item: makeWatchDetail({
        playback_variants: [
          {
            variant_id: "movie",
            part_count: 2,
            parts: [
              { part_index: 1, default_file_id: 11, total_duration: 120, versions: [version(11)] },
              { part_index: 2, default_file_id: 21, total_duration: 120, versions: [version(21)] },
            ],
          },
          {
            variant_id: "single",
            part_count: 1,
            parts: [{ part_index: 1, total_duration: 240, versions: [version(31)] }],
          },
        ],
        user_data: {
          played: false,
          is_in_progress: true,
          position_seconds: 155,
          duration_seconds: 240,
          last_file_id: 999,
        },
      }),
      currentProfile: profile,
    });

    expect(props).toMatchObject({ initialPosition: 0, forceInitialPosition: false });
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

  it("overrides watch subtitle defaults when a pre-play subtitle choice is present", () => {
    const props = buildWatchPageProps({
      request: createWatchRouteRequest({
        contentId: "movie-1",
        prePlaySubtitleMode: "explicit",
        prePlaySubtitleSelection: {
          source: "downloaded",
          language: "en",
          codec: "srt",
          label: "English SDH",
          hearing_impaired: true,
        },
      }),
      item: makeWatchDetail({
        effective_subtitle_language: "fr",
        effective_subtitle_mode: "off",
      }),
      currentProfile: profile,
    });

    expect(props).toMatchObject({
      preferredSubtitleLanguage: "en",
      subtitleMode: "always",
      preferredSubtitleTrackSignature: {
        source: "downloaded",
        language: "en",
        codec: "srt",
        label: "English SDH",
        hearing_impaired: true,
      },
    });
  });

  it.each([
    ["dvd_subtitle", { 42: 0 }],
    // Embedded PGS arrives as a sidecar the player draws, so a refused start
    // is not the subtitle's doing.
    ["pgs", {}],
  ] as const)(
    "passes a selected %s subtitle ordinal into the initial playback request",
    (codec, bitmapIndexes) => {
      const props = buildWatchPageProps({
        request: createWatchRouteRequest({
          contentId: "movie-1",
          fileId: 42,
          prePlaySubtitleMode: "explicit",
          prePlaySubtitleSelection: {
            source: "embedded",
            language: "en",
            codec,
            label: "English PGS",
            track_index: 4,
          },
        }),
        item: makeWatchDetail({
          versions: [
            {
              file_id: 42,
              resolution: "2160p",
              codec_video: "hevc",
              codec_audio: "truehd",
              hdr: true,
              container: "mkv",
              file_size: 1,
              duration: 120,
              bitrate: 25_000,
              effective_audio_track_index: 0,
              effective_audio_language: "en",
              subtitle_tracks: [
                {
                  index: 4,
                  language: "en",
                  codec,
                  title: "English PGS",
                },
              ],
            },
          ],
          subtitles: [
            {
              source: "embedded",
              language: "en",
              codec,
              forced: false,
              title: "English PGS",
            },
          ],
        }),
        currentProfile: profile,
      });

      // Bitmap burn-in rides the normal start request, while its separate marker
      // enables the subtitle-free fallback if that start is refused.
      expect(props.initialSubtitleTrackIndexByFileId).toEqual({ 42: 0 });
      expect(props.initialBitmapSubtitleTrackIndexByFileId).toEqual(bitmapIndexes);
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

  // The picked track's index belongs to the file the item page described; on
  // another file with the same tracks the first match plays.
  it("starts on the picked one of two tracks with nothing to tell them apart", () => {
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
      subtitle_tracks: [
        { ...untitled, index: 2 },
        { ...untitled, index: 3 },
      ],
    } satisfies FileVersion;
    const otherVersion = { ...version, file_id: 8 };
    const taggedVersion = {
      ...version,
      file_id: 9,
      subtitle_tracks: [{ ...untitled, index: 2, language: "fr" }],
    };
    const props = buildWatchPageProps({
      request: createWatchRouteRequest({
        contentId: "movie-1",
        fileId: 7,
        prePlaySubtitleMode: "explicit",
        prePlaySubtitleSelection: {
          source: "embedded",
          language: "unknown",
          codec: "subrip",
          label: "",
          track_index: 3,
        },
      }),
      item: makeWatchDetail({ versions: [version, otherVersion, taggedVersion] }),
      currentProfile: profile,
    });

    // A pick with no language leaves the profile language available for
    // subtitle search and versions without the selected track.
    expect(props.preferredSubtitleLanguage).toBe("fr");
    expect(props.initialSubtitleTrackIndexByFileId).toEqual({ 7: 1, 8: 0, 9: 0 });
  });

  it.each([
    { first: { default: false }, second: { default: true }, expected: 0 },
    { first: { title: "Commentary" }, second: {}, expected: 1 },
    { first: { title: "English" }, second: { title: "French" }, expected: 0 },
  ])(
    "restores a blank subtitle signature consistently with $first and $second",
    ({ first, second, expected }) => {
      const subtitle_tracks = [
        { index: 2, codec: "subrip", external: false, ...first },
        { index: 3, codec: "subrip", external: false, ...second },
      ];
      const signature = { source: "embedded", language: "", codec: "subrip", label: "" } as const;
      const picked = resolveAutoSubtitleSelection({
        candidates: buildPrePlaySubtitleCandidates(subtitle_tracks, []).all,
        preferredSubtitleTrackSignature: signature,
        subtitleMode: "always",
      });
      const props = buildWatchPageProps({
        request: makeRequest(),
        item: makeWatchDetail({
          versions: [
            {
              file_id: 7,
              resolution: "1080p",
              codec_video: "h264",
              codec_audio: "aac",
              hdr: false,
              container: "mkv",
              file_size: 1,
              duration: 1,
              bitrate: 1,
              subtitle_tracks,
            },
          ],
          effective_subtitle_mode: "always",
          effective_subtitle_language: "",
          effective_subtitle_track_signature: signature,
        }),
        currentProfile: profile,
      });
      expect([picked?.index, props.initialSubtitleTrackIndexByFileId?.[7]]).toEqual([
        subtitle_tracks[expected]?.index,
        expected,
      ]);
    },
  );
});
