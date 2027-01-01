import { expect, it } from "vitest";

import { createEmptyQueryDefinition, type QueryDefinition } from "@/api/types";
import { audiobookGroupQuery } from "./libraryPageSearchParams";

function sortedBy(field: QueryDefinition["sort"]["field"], order: "asc" | "desc"): QueryDefinition {
  return { ...createEmptyQueryDefinition(), sort: { field, order } };
}

it("opens a series in its own order, whatever sort was chosen", () => {
  const query = audiobookGroupQuery(sortedBy("title", "asc"), "series", "Stone Path");
  expect(query.sort).toEqual({ field: "series", order: "asc" });
  expect(query.groups).toEqual([
    { match: "all", rules: [{ field: "series", op: "is", value: "Stone Path" }] },
  ]);
  expect(audiobookGroupQuery(sortedBy("year", "desc"), "series", "Stone Path").sort.field).toBe(
    "series",
  );
});

it("opens an author or narrator in the chosen sort, but not in the last series' order", () => {
  const chosen = sortedBy("year", "desc");
  expect(audiobookGroupQuery(chosen, "authors", "Vera Holt").sort).toEqual(chosen.sort);
  expect(audiobookGroupQuery(chosen, "narrators", "Vera Holt").sort).toEqual(chosen.sort);
  expect(audiobookGroupQuery(sortedBy("series", "asc"), "authors", "Vera Holt").sort).toEqual({
    field: "title",
    order: "asc",
  });
});
