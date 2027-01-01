import { expect, it } from "vitest";

import { tvChannel } from "./adminTv.test-support";
import { bulkEnabledItems, channelFilter, SORT_PARAM } from "./channelList";
import { videoLibraries } from "./channelRule";
import { withGroupReplaced } from "./collectionContents";
import { rebase } from "./useGuardedEditor";

it("rebases a form field by field and says which fields moved, stayed or collide", () => {
  const previous = { name: "A", number: "1", genres: ["Drama"], ordering: "shuffle" };
  const latest = { name: "A2", number: "1", genres: ["Drama", "Comedy"], ordering: "added" };
  const draft = { name: "Mine", number: "1", genres: ["Drama"], ordering: "aired" };
  expect(rebase(draft, previous, latest)).toEqual({
    next: { name: "Mine", number: "1", genres: ["Drama", "Comedy"], ordering: "aired" },
    updated: ["genres"],
    kept: ["name", "ordering"],
    overwrites: ["name", "ordering"],
  });
});

it("turns the list's choices into the filter the server applies, and sends nothing it was not asked", () => {
  const none = { search: "", state: "all", collection: "all", origin: "all" } as const;
  expect(channelFilter(none)).toEqual({});
  expect(channelFilter({ ...none, search: "  news " })).toEqual({ q: "news" });
  expect(channelFilter({ ...none, state: "on" })).toEqual({ available: true });
  expect(channelFilter({ ...none, state: "off" })).toEqual({ enabled: false });
  // Nothing to play is a scheduled channel with no rule: the server leaves live channels out.
  expect(channelFilter({ ...none, state: "noRule" })).toEqual({ has_rule: false });
  expect(channelFilter({ ...none, state: "sourceOff" })).toEqual({ source_enabled: false });
  expect(channelFilter({ ...none, collection: "none" })).toEqual({ uncollected: true });
  expect(channelFilter({ ...none, collection: { id: "3" } })).toEqual({ collection_id: "3" });
  expect(channelFilter({ ...none, origin: "scheduled" })).toEqual({ kind: "scheduled" });
  expect(channelFilter({ ...none, origin: "live" })).toEqual({ kind: "live" });
  expect(
    channelFilter({ search: "5", state: "off", collection: "none", origin: { sourceId: "s1" } }),
  ).toEqual({ q: "5", enabled: false, uncollected: true, source_id: "s1" });
  expect(SORT_PARAM).toEqual({
    number: "number",
    name: "name",
    newest: "-created_at",
    oldest: "created_at",
  });
});

it("bulk-edits only the channels that would change, each with its listed etag", () => {
  const channels = [
    tvChannel({ id: "1", enabled: true, etag: '"a"' }),
    tvChannel({ id: "2", enabled: false, etag: '"b"' }),
  ];
  expect(bulkEnabledItems(channels, true)).toEqual([{ id: "2", etag: '"b"', enabled: true }]);
});

it("offers every library the server counts as movies or TV, whatever its spelling", () => {
  const libraries = ["movies", "Movie", " tv ", "show", "tvshows", "series", "mixed", "ebooks"].map(
    (type, id) => ({ id, type }),
  );
  expect(videoLibraries(libraries, []).map((library) => library.type)).toEqual(
    libraries.slice(0, 7).map((library) => library.type),
  );
  // A library the rule already names stays listed so it can be unticked.
  expect(videoLibraries(libraries, ["7"])).toHaveLength(8);
});

it("keeps left-out channels left out when a renamed group takes another's place", () => {
  const group = (name: string) => ({
    source_id: "s1",
    group: name,
    channel_count: 2,
    left_out_count: 1,
    state: "following" as const,
  });
  const now = { channelIds: ["a"], groups: [group("Sports"), group("News")], leftOut: ["b"] };
  const replaced = withGroupReplaced(now, group("Sports"), group("Live sports"));
  expect(replaced.groups.map((held) => held.group)).toEqual(["Live sports", "News"]);
  expect(replaced.leftOut).toEqual(["b"]);
  // One it keeps already is not kept twice.
  const twice = withGroupReplaced(now, group("Sports"), group("News"));
  expect(twice.groups.map((held) => held.group)).toEqual(["News"]);
});
