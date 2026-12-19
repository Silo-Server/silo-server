import { describe, expect, it } from "vitest";

import { visibleUserSettingsGroups, type UserSettingsNavAccess } from "./userSettingsNav";

const listedPaths = (access: UserSettingsNavAccess) =>
  visibleUserSettingsGroups(access).flatMap((group) => group.items.map((item) => item.path));

describe("visibleUserSettingsGroups", () => {
  it.each([
    ["a profile while user keys are off", false, false, false],
    ["a profile while user keys are on", true, false, true],
    ["a profile that still holds keys", false, true, true],
  ])("lists API Keys for %s: %s", (_, userKeysEnabled, holdsKeys, listed) => {
    const paths = listedPaths({
      canManageProfiles: true,
      requestsEnabled: true,
      apiKeys: { userKeysEnabled, holdsKeys },
    });
    expect(paths.includes("api-keys")).toBe(listed);
  });
});

describe("Getting started", () => {
  it.each([
    [false, false],
    [true, true],
  ])("is listed when the server offers the compact introduction (%s): %s", (compact, listed) => {
    const paths = listedPaths({
      canManageProfiles: false,
      requestsEnabled: false,
      apiKeys: { userKeysEnabled: false, holdsKeys: false },
      compactOnboarding: compact,
    });
    expect(paths.includes("getting-started")).toBe(listed);
  });
});
