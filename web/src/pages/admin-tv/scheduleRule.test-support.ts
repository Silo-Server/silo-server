import type { AdminTvSchedulePreview, AdminTvScheduleRule } from "@/api/v2/adminTv";

export const START = Date.parse("2026-01-02T19:00:00Z");
export const iso = (ms: number) => new Date(ms).toISOString();
export const HOUR = 3_600_000;

export const storedRule: AdminTvScheduleRule = {
  sources: { library_collection_ids: ["lc_1"], series_ids: [], match: "any" },
  filter: { media_scope: "video", library_ids: [], match: "all", groups: [] },
  selector: {},
  ordering: "shuffle_shows",
  seed: 41,
  anchor_at: iso(START),
};

export function preview(overrides: Partial<AdminTvSchedulePreview> = {}): AdminTvSchedulePreview {
  return {
    count_only: false,
    title_count: 8,
    movie_count: 7,
    series_count: 1,
    episode_count: 12,
    candidate_count: 19,
    truncated: false,
    airtime: [],
    capped: false,
    above_1080p_count: 0,
    runtime_seconds: 84_240,
    repeats_after_seconds: 84_240,
    from: iso(START),
    to: iso(START + 24 * HOUR),
    slots: [
      {
        kind: "program",
        start_at: iso(START),
        end_at: iso(START + 96 * 60_000),
        program_count: 1,
        media_item_id: "m1",
        media_type: "movie",
        title: "Night Harbor",
        year: 1968,
        content_rating: "R",
      },
      {
        kind: "program",
        start_at: iso(START + 96 * 60_000),
        end_at: iso(START + 140 * 60_000),
        program_count: 1,
        media_item_id: "e1",
        media_type: "episode",
        title: "Cold Meridian",
        subtitle: "Pilot",
        season_number: 1,
        episode_number: 1,
      },
      {
        kind: "block",
        start_at: iso(START + 140 * 60_000),
        end_at: iso(START + 170 * 60_000),
        program_count: 14,
      },
    ],
    ...overrides,
  };
}

/** A rule as the server reads it back: every member, never null. */
export function readRule(body: Record<string, unknown>): AdminTvScheduleRule {
  return {
    ...storedRule,
    ordering: body.ordering as AdminTvScheduleRule["ordering"],
    sources: {
      library_collection_ids: [],
      series_ids: [],
      match: "any",
      ...(body.sources as object),
    },
    filter: {
      media_scope: "video",
      library_ids: [],
      match: "all",
      groups: [],
      ...(body.filter as object),
    },
  };
}
