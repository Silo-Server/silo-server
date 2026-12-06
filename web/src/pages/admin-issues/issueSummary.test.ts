import { describe, expect, it } from "vitest";

import type { AdminIssueDetail } from "@/api/v2/adminIssues";
import { t } from "@/i18n";
import {
  adminIssueHref,
  externalProviderLinks,
  formatAdminIssuePaths,
  formatAdminIssueSummary,
  pathBasename,
} from "./issueSummary";

function baseIssue(overrides: Partial<AdminIssueDetail> = {}): AdminIssueDetail {
  return {
    etag: '"issue:iss-1:1"',
    id: "iss-1",
    status: "open",
    category: "version",
    target: {
      kind: "movie",
      content_id: "mov-1",
      title: "In Your Dreams",
      year: 2025,
    },
    version: null as unknown as AdminIssueDetail["version"],
    report_count: 1,
    tracker: { state: "none", synced_at: null },
    resolved_at: null,
    created_at: "2026-11-30T22:15:00Z",
    updated_at: "2026-11-30T22:15:00Z",
    reports: [
      {
        id: "rep-1",
        user_id: "1",
        profile_id: "p1",
        reporter_name: "VALFAM",
        description: "Plays wrong movie. It plays a foreign film.",
        created_at: "2026-11-30T22:15:00Z",
      },
    ],
    activity: [],
    ...overrides,
  };
}

describe("issueSummary", () => {
  it("builds a complete summary for an all-versions movie issue with multiple files", () => {
    const issue = baseIssue({
      provider_ids: { tmdb: "12345", imdb: "tt1234567" },
      files: [
        {
          file_id: "10",
          file_path: "/media/movies/In Your Dreams (2025)/In.Your.Dreams.2025.2160p.mkv",
          library_name: "Movies",
          label: "2160p HDR · HEVC",
          hdr: true,
          file_size: 10 * 1024 * 1024 * 1024,
          present: true,
        },
        {
          file_id: "11",
          file_path: "/media/movies/In Your Dreams (2025)/In.Your.Dreams.2025.1080p.mkv",
          library_name: "Movies",
          label: "1080p · H264",
          hdr: false,
          file_size: 4 * 1024 * 1024 * 1024,
          present: true,
        },
      ],
    });

    const summary = formatAdminIssueSummary(issue, { t });
    expect(summary).toContain("In Your Dreams (2025) — Wrong version or edition");
    expect(summary).toContain("Status: Open");
    expect(summary).not.toContain("/admin/issues");
    expect(summary).not.toContain("/item/");
    expect(summary).toContain("IDs: TMDB 12345, IMDb tt1234567");
    expect(summary).toContain("Version: All versions");
    expect(summary).toContain("Files:");
    expect(summary).toContain("/media/movies/In Your Dreams (2025)/In.Your.Dreams.2025.2160p.mkv");
    expect(summary).toContain("/media/movies/In Your Dreams (2025)/In.Your.Dreams.2025.1080p.mkv");
    expect(summary).toContain("Report (1):");
    expect(summary).not.toContain("VALFAM");
    expect(summary).toContain("  Plays wrong movie. It plays a foreign film.");
  });

  it("includes episode details, single missing file, playback context, observations, and comments", () => {
    const issue = baseIssue({
      category: "audio",
      target: {
        kind: "episode",
        content_id: "ep-1",
        series_id: "ser-1",
        season_number: 1,
        episode_number: 3,
        title: "Severance",
        episode_title: "In Perpetuity",
        year: 2022,
      },
      version: {
        file_id: "42",
        label: "2160p HDR · HEVC",
        hdr: true,
      },
      provider_ids: { tmdb: "95396", tvdb: "371980" },
      episode_provider_ids: { imdb: "tt11280740", tvdb: "888888" },
      files: [
        {
          file_id: "42",
          file_path: "/media/tv/Severance/Season 01/S01E03.mkv",
          library_name: "TV",
          label: "2160p HDR · HEVC",
          hdr: true,
          present: false,
        },
      ],
      reports: [
        {
          id: "rep-1",
          user_id: "1",
          profile_id: "p1",
          reporter_name: "Alex",
          description: "Audio out of sync.",
          position_ms: 754000,
          playback_context: {
            session_id: "sess-1",
            ended: false,
            play_method: "direct",
            client_name: "Silo Web",
            client_version: "1.0",
            audio_track_index: 1,
            subtitle: null,
          },
          client_observations: {
            subtitle_delay_ms: -250,
            dropped_frames: 12,
            decode_engine: "videotoolbox",
          },
          created_at: "2026-11-30T22:15:00Z",
        },
      ],
      activity: [
        {
          id: "act-1",
          kind: "status",
          audience: "reporters",
          author: "admin",
          body: "",
          status_from: "open",
          status_to: "resolved",
          created_at: "2026-11-30T23:00:00Z",
        },
        {
          id: "act-2",
          kind: "comment",
          audience: "report",
          report_id: "rep-1",
          author: "reporter",
          author_name: "Alex",
          body: "Still happens after seeking.",
          created_at: "2026-11-30T23:05:00Z",
        },
      ],
    });

    const summary = formatAdminIssueSummary(issue, { t });
    expect(summary).toContain("Severance (2022) · S01E03 · In Perpetuity — Audio");
    expect(summary).toContain("Version: 2160p HDR · HEVC");
    expect(summary).toContain("File: /media/tv/Severance/Season 01/S01E03.mkv (TV, Missing)");
    expect(summary).toContain("at 12:34");
    expect(summary).toContain("Playback: direct, Silo Web 1.0, Audio track 1");
    expect(summary).toContain(
      "Client: Subtitle delay -250 ms, Dropped frames 12, Decoder videotoolbox",
    );
    expect(summary).toContain("Comments:");
    expect(summary).not.toContain("Alex");
    expect(summary).toContain("Reporter (");
    expect(summary).toContain("Still happens after seeking.");
  });

  it("formats series folder paths and validates external provider links", () => {
    const issue = baseIssue({
      target: {
        kind: "episode",
        content_id: "ep-1",
        series_id: "ser-1",
        season_number: 2,
        episode_number: 5,
        title: "Severance",
      },
      provider_ids: { tmdb: "95396", imdb: "tt11280740", tvdb: "not-a-number" },
      episode_provider_ids: { tvdb: "9001" },
      folder_paths: ["/media/tv/Severance (2022)"],
    });

    expect(externalProviderLinks(issue)).toEqual([
      {
        provider: "TMDB",
        id: "95396",
        href: "https://www.themoviedb.org/tv/95396/season/2/episode/5",
      },
      {
        provider: "IMDb",
        id: "tt11280740",
        href: "https://www.imdb.com/title/tt11280740",
      },
      {
        provider: "TVDB",
        id: "9001",
        href: "https://thetvdb.com/dereferrer/episode/9001",
      },
    ]);

    expect(formatAdminIssuePaths(issue)).toBe("/media/tv/Severance (2022)");
    expect(adminIssueHref("iss 1/2")).toBe("/admin/issues?issue=iss%201%2F2");
    expect(pathBasename("/media/tv/Severance (2022)/")).toBe("Severance (2022)");
    expect(pathBasename("C:\\Media\\Movie.mkv")).toBe("Movie.mkv");
  });
});
