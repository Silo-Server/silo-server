import { Cast, Smartphone } from "lucide-react";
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

  it("uses Smartphone instead of Cast for Connect Apps", () => {
    const items = visibleUserSettingsGroups({
      canManageProfiles: true,
      requestsEnabled: true,
      apiKeys: { userKeysEnabled: true, holdsKeys: false },
    }).flatMap((group) => group.items);

    const connectApps = items.find((item) => item.path === "connect-apps");
    expect(connectApps?.icon).toBe(Smartphone);
    expect(connectApps?.icon).not.toBe(Cast);
  });
});
