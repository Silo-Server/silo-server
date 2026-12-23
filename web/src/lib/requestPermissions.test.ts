import { describe, expect, it } from "vitest";
import {
  changedPermissions,
  permissionDrafts,
  permissionErrors,
  permissionRows,
  permissionSettings,
  resolvePermission,
  rowsWithoutSetting,
  serverLimits,
  type PermissionSetting,
  type RequestPermission,
} from "./requestPermissions";

const permission = (key: string, media_types: string[]): RequestPermission => ({
  key,
  shared: key.startsWith("request."),
  name: key,
  description: "",
  media_types,
});
const setting = (change: Partial<PermissionSetting>): PermissionSetting => ({
  permission: "extra",
  media_type: "movie",
  level: "inherit",
  limit_mode: "inherit",
  max_requests: null,
  window_days: null,
  ...change,
});
const rows = permissionRows([
  permission("request.approve", ["movie"]),
  permission("extra", ["movie", "series"]),
]);
const [approve, movie, series] = rows;

describe("permissionSettings", () => {
  it("sends back what other permissions had, which a save would otherwise remove", () => {
    const other = setting({ permission: "gone", level: "allowed", limit_mode: "unlimited" });
    const saved = [other, setting({ level: "off" })];
    const drafts = permissionDrafts(rows, saved, "group");
    expect(permissionSettings(rows, drafts, saved)).toEqual(saved);
  });

  it("leaves out what inherits, but records every decision of the server", () => {
    expect(permissionSettings(rows, permissionDrafts(rows, [], "account"), [])).toEqual([]);
    const server = permissionSettings(rows, permissionDrafts(rows, [], "server"), []);
    expect(
      server.map((one) => [one.permission, one.media_type, one.level, one.limit_mode]),
    ).toEqual([
      // The right to approve has no limit to set.
      ["request.approve", "movie", "off", "inherit"],
      ["extra", "movie", "off", "unlimited"],
      ["extra", "series", "off", "unlimited"],
    ]);
  });

  it("sends the numbers of a custom limit only", () => {
    const drafts = permissionDrafts(rows, [], "group");
    drafts[movie!.key] = {
      level: "allowed",
      limit: "custom",
      maxRequests: " 2 ",
      windowDays: "30",
    };
    drafts[series!.key] = { level: "off", limit: "inherit", maxRequests: "9", windowDays: "9" };
    expect(permissionSettings(rows, drafts, [])).toEqual([
      setting({ level: "allowed", limit_mode: "custom", max_requests: 2, window_days: 30 }),
      setting({ media_type: "series", level: "off" }),
    ]);
  });
});

it("checks a custom limit against what the server takes", () => {
  const custom = (maxRequests: string, windowDays: string) =>
    Object.keys(
      permissionErrors({ row: { level: "allowed", limit: "custom", maxRequests, windowDays } })
        .row ?? {},
    );
  expect(custom("0", "3650")).toEqual([]);
  expect(custom("-1", "3651")).toEqual(["maxRequests", "windowDays"]);
  expect(custom("1.5", "0")).toEqual(["maxRequests", "windowDays"]);
});

it("resolves level and limit from the nearest layer that sets each", () => {
  const layers = [
    ["account", [setting({ level: "allowed" })]],
    ["group", [setting({ level: "off", limit_mode: "custom", max_requests: 2, window_days: 7 })]],
    ["server", [setting({ level: "approval", limit_mode: "unlimited" })]],
  ] as const;
  expect(resolvePermission(movie!, layers)).toEqual({
    level: "allowed",
    levelSource: "account",
    quota: { unlimited: false, max: 2, days: 7 },
    quotaSource: "group",
  });
  // Nobody set it: off.
  expect(resolvePermission(approve!, layers)).toMatchObject({
    level: "off",
    levelSource: undefined,
  });
});

describe("the basic permission", () => {
  const [music] = permissionRows([permission("request", ["music"])]);
  const server = serverLimits({
    requests_enabled: true,
    global_auto_approval_enabled: false,
    global_max_requests: 5,
    global_window_days: 0,
  });
  const own = setting({ permission: "request", media_type: "music", level: "off" });

  it("follows the request settings until a type is given its own, and is never left to decide", () => {
    const base = permissionDrafts([music!], [], "server");
    expect(base[music!.key]).toMatchObject({ level: "inherit", limit: "inherit" });
    expect(rowsWithoutSetting([music!], [])).toEqual([]);
    expect(permissionSettings([music!], base, [])).toEqual([]);
    const draft = { [music!.key]: { ...base[music!.key]!, level: "off" as const } };
    expect(changedPermissions(draft, base)).toEqual([music!.key]);
    expect(permissionSettings([music!], draft, [])).toEqual([own]);
  });

  it("takes the nearest scope, and in one scope what it says of the type", () => {
    const inherits = { limit_mode: "inherit", approval_mode: "inherit" } as const;
    const auto = { limit_mode: "inherit", approval_mode: "auto" } as const;
    const resolved = (group: typeof inherits | typeof auto, says: PermissionSetting[]) =>
      resolvePermission(music!, [
        ["group", says, group],
        ["server", [own], server],
      ]);
    expect(resolved(inherits, [])).toEqual({
      level: "off",
      levelSource: "server",
      quota: { unlimited: false, max: 5, days: 7 },
      quotaSource: "server",
    });
    expect(resolved(auto, [])).toMatchObject({ level: "allowed", levelSource: "group" });
    expect(resolved(auto, [{ ...own, level: "approval" }])).toMatchObject({ level: "approval" });
  });
});
