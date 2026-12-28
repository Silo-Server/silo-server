import { describe, expect, it } from "vitest";
import type { RequestRouteConditions } from "@/api/v2/adminRequests";

import { conditionRows, rowsToConditions } from "./requestRoutingModel";

describe("condition rows", () => {
  it("round-trips includes, exclusions, years and a rating", () => {
    const conditions: RequestRouteConditions = {
      anime: false,
      genre_ids: [16],
      exclude_genre_ids: [27],
      exclude_original_languages: ["en"],
      year_from: 1990,
      series_statuses: ["ended", "cancelled"],
      max_content_rating: "PG-13",
      requester_user_ids: [2],
    };
    const rows = conditionRows(conditions);
    expect(rows.map((row) => row.kind)).toEqual([
      "anime",
      "genre",
      "genre",
      "language",
      "year",
      "status",
      "rating",
      "requester",
    ]);
    expect(rows[2]).toEqual({ kind: "genre", mode: "none", values: ["27"] });
    expect(rowsToConditions(rows)).toEqual(conditions);
  });
});
