import { describe, expect, it } from "vitest";

import { visibleUserSettingsGroups, type UserSettingsNavAccess } from "./userSettingsNav";

const listedPaths = (access: UserSettingsNavAccess) =>
  visibleUserSettingsGroups(access).flatMap((group) => group.items.map((item) => item.path));

describe("visibleUserSettingsGroups", () => {
  it.each([
    ["a regular account while user keys are off", false, false, false, false],
    ["a regular account while user keys are on", false, true, false, true],
    ["a regular account that still holds keys", false, false, true, true],
    ["an admin account while user keys are off", true, false, false, true],
  ])("lists API Keys for %s: %s", (_, accountIsAdmin, userKeysEnabled, holdsKeys, listed) => {
    const paths = listedPaths({
      canManageProfiles: true,
      requestsEnabled: true,
      apiKeys: { accountIsAdmin, userKeysEnabled, holdsKeys },
    });
    expect(paths.includes("api-keys")).toBe(listed);
  });
});
