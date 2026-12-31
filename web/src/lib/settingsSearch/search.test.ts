import { describe, expect, it } from "vitest";

import { buildAdminCommandNavSections } from "@/lib/adminNavigation";
import { visibleUserSettingsGroups } from "@/lib/userSettingsNav";
import { SETTINGS_SEARCH_PHRASES } from "./phrases";
import { createSettingsSearch } from "./search";

const admin = buildAdminCommandNavSections([], { policyEditorAvailable: true });
const personal = visibleUserSettingsGroups({
  canManageProfiles: true,
  requestsEnabled: true,
  apiKeys: { userKeysEnabled: true, holdsKeys: true },
});

const searches = { admin: createSettingsSearch(admin), personal: createSettingsSearch(personal) };

function find(query: string, area: keyof typeof searches) {
  return searches[area](query).map(({ item, setting }) =>
    `${item.href} ${setting?.label ?? ""}`.trim(),
  );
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
    ["personal", "authenticator app", "/settings/account Two-step sign-in"],
  ] as const)("answers a plain %s question: %s", (area, query, expected) => {
    const found = find(query, area);
    expect(found.slice(0, 3)).toContain(expected);
  });

  it("keeps revocation reachable without offering creation when personal keys are disabled", () => {
    const groups = visibleUserSettingsGroups({
      canManageProfiles: false,
      requestsEnabled: false,
      apiKeys: { userKeysEnabled: false, holdsKeys: true },
    });
    const search = createSettingsSearch(groups);
    expect(search("revoke token")[0]?.item.href).toBe("/settings/api-keys");
    expect(
      search("create key").some(({ setting }) => setting?.id === "web.settings.apiKeys.createKey"),
    ).toBe(false);
  });

  it.each([
    ["separate account for partner", "/admin/users"],
    ["how do I change my password", "/settings/account"],
    ["How to change  my password?", "/settings/account"],
    ["active sign-ins", "/settings/sessions"],
    ["lost my phone", "/settings/sessions"],
    ["authenticator app", "/settings/account"],
    ["token for a script", "/admin/api-keys"],
  ])("distinguishes personal and server requests in the admin palette: %s", (query, href) => {
    const search = createSettingsSearch([
      ...admin,
      ...personal.map((group) => ({ ...group, secondary: true })),
    ]);
    expect(search(query)[0]?.item.href).toBe(href);
    expect(search("minimum password length")[0]?.item.href).toBe("/admin/settings/sign-in");
  });

  it("answers a lost phone with signing it out", () => {
    expect(find("lost my phone", "personal")[0]).toMatch(/^\/settings\/sessions/);
  });

  it("treats words for the same thing alike", () => {
    // No label or phrase says "flicks"; "movie" is what they say.
    expect(find("group flicks together", "admin")[0]).toBe("/admin/collections");
  });

  it("distinguishes a server journal from logging in", () => {
    expect(find("journal", "admin")[0]).toBe("/admin/logs");
    expect(find("log in", "admin")[0]).toBe("/admin/settings/sign-in");
  });

  it("shows nothing for nonsense", () => {
    expect(find("xqzv", "admin")).toEqual([]);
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
