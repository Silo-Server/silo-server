import { readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";

import { buildAdminCommandNavSections } from "@/lib/adminNavigation";
import { visibleUserSettingsGroups } from "@/lib/userSettingsNav";
import { SETTINGS_SEARCH_PHRASES } from "./phrases";
import { createSettingsSearch, type SettingsSearchData } from "./search";
import { parseWordVectors } from "./wordVectors";

const file = readFileSync(path.resolve("src/lib/settingsSearch/wordVectors.bin"));
const vectors = parseWordVectors(
  file.buffer.slice(file.byteOffset, file.byteOffset + file.byteLength) as ArrayBuffer,
);
const admin = buildAdminCommandNavSections([], { policyEditorAvailable: true });
const personal = visibleUserSettingsGroups({
  canManageProfiles: true,
  requestsEnabled: true,
  apiKeys: { userKeysEnabled: true, holdsKeys: true },
});

function find(query: string, area: "admin" | "personal", data: SettingsSearchData) {
  const search =
    area === "admin" ? createSettingsSearch(admin, data) : createSettingsSearch(personal, data);
  return search(query).map(({ item, setting }) => `${item.href} ${setting?.label ?? ""}`.trim());
}

describe("settings search", () => {
  it.each([
    [
      "admin",
      "how do i stop people from downloading stuff",
      "/admin/settings/downloads Allow downloads",
    ],
    [
      "admin",
      "my cpu is maxed out when someone watches",
      "/admin/settings/playback Hardware acceleration",
    ],
    ["admin", "can my mom make her own account", "/admin/settings/sign-in Public signups"],
    ["admin", "watch my stuff when im not home", "/admin/settings/network-access"],
    ["admin", "overseer", "/admin/settings/requests"],
    ["personal", "the words on screen are tiny", "/settings/subtitle-appearance Font size"],
    ["personal", "stop kids watching scary movies", "/settings/profiles Maximum content rating"],
    ["personal", "voices dont match their mouths", "/settings/devices Audio sync offset"],
  ] as const)("answers a plain %s question: %s", (area, query, expected) => {
    const found = find(query, area, { phrases: SETTINGS_SEARCH_PHRASES, vectors });
    expect(found.slice(0, 3)).toContain(expected);
  });

  it("understands a word no label, keyword or phrase has", () => {
    const query = "nightly archive";
    expect(find(query, "admin", { vectors })[0]).toBe("/admin/backups");
  });

  it("ranks labels and shows nothing for nonsense before anything has loaded", () => {
    expect(find("hardware acceleration", "admin", {})[0]).toBe(
      "/admin/settings/playback Hardware acceleration",
    );
    expect(find("xqzv", "admin", {})).toEqual([]);
  });

  it("has phrases only for pages and settings that exist", () => {
    const known = new Map<string, Set<string | undefined>>();
    for (const group of [...admin, ...personal]) {
      for (const item of group.items) {
        known.set(item.href, new Set(item.settings?.map((setting) => setting.id)));
      }
    }
    const dead = Object.entries(SETTINGS_SEARCH_PHRASES).flatMap(([href, { settings }]) =>
      known.has(href)
        ? Object.keys(settings ?? {}).filter((id) => !known.get(href)!.has(id))
        : [href],
    );
    expect(dead).toEqual([]);
  });
});
