import { describe, expect, it } from "vitest";
import type { RequestRouteConditions } from "@/api/v2/adminRequests";

import { conditionRows, rowsToConditions } from "./requestRoutingModel";
import { conditionsCover } from "./requestRoutingWarnings";
import { supportedMediaTypesForConfig } from "./requestIntegrationMediaTypes";
import { serverServesMediaType } from "./requestServerModel";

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

describe("never-used rules", () => {
  it("covers a narrower rule, and only then", () => {
    expect(conditionsCover({ anime: true }, { anime: true, genre_ids: [16] })).toBe(true);
    expect(conditionsCover({ genre_ids: [16, 10751] }, { genre_ids: [16] })).toBe(true);
    expect(conditionsCover({ genre_ids: [16] }, { genre_ids: [16, 10751] })).toBe(false);
    expect(conditionsCover({ genre_ids: [16] }, { anime: true })).toBe(false);
    expect(conditionsCover({ anime: true }, { anime: false })).toBe(false);
    expect(
      conditionsCover({ exclude_original_languages: ["en"] }, { original_languages: ["ja", "ko"] }),
    ).toBe(true);
    // A title has many genres, so wanting Animation does not rule out Horror.
    expect(conditionsCover({ exclude_genre_ids: [27] }, { genre_ids: [16] })).toBe(false);
    expect(conditionsCover({ exclude_genre_ids: [27] }, { exclude_genre_ids: [27, 53] })).toBe(
      true,
    );
    expect(conditionsCover({ year_from: 1980 }, { year_from: 1990, year_to: 1999 })).toBe(true);
    expect(conditionsCover({ year_to: 1989 }, { year_from: 1980 })).toBe(false);
    expect(conditionsCover({ max_content_rating: "PG-13" }, { max_content_rating: "TV-Y7" })).toBe(
      true,
    );
    expect(conditionsCover({ max_content_rating: "PG" }, { max_content_rating: "PG-13" })).toBe(
      false,
    );
    expect(conditionsCover({ max_content_rating: "PG" }, {})).toBe(false);
    // A series has one status, so wanting Returning rules out Ended.
    expect(
      conditionsCover({ exclude_series_statuses: ["ended"] }, { series_statuses: ["returning"] }),
    ).toBe(true);
  });
});

it("takes a connection's media types from its plugin and keeps older connections scoped", () => {
  const config = { service_kind: "index" };
  const saved = {
    id: "1",
    name: "Index",
    enabled: true,
    base_url: "",
    plugin_config: config,
    supported_media_types: ["movie"],
  };
  const options = {
    service_kind: [{ value: "index", label: "Index" }],
    supported_media_types: [{ value: "series", label: "Series" }],
  };
  expect(supportedMediaTypesForConfig(config, saved, options)).toEqual(["series"]);
  expect(serverServesMediaType(saved, "series")).toBe(false);
  expect(supportedMediaTypesForConfig(config, saved)).toEqual(["movie"]);
  expect(supportedMediaTypesForConfig(config, null)).toBeUndefined();
  expect(
    supportedMediaTypesForConfig(config, { ...saved, supported_media_types: [] }),
  ).toBeUndefined();
  expect(supportedMediaTypesForConfig({ service_kind: "new" }, saved, options)).toBeUndefined();
  expect(supportedMediaTypesForConfig({}, null)).toEqual([]);
});
