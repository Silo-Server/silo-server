import { cleanup, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";

import type { Profile, User } from "@/api/types";
import type { useAuth } from "@/hooks/useAuth";
import { useSettingsReturnPath } from "./useSettingsReturnPath";

let profileId = "ana";
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () =>
    ({ user: { id: 1 } as User, profile: { id: profileId } as Profile }) as ReturnType<
      typeof useAuth
    >,
}));

function Shell({ inSettings }: { inSettings: boolean }) {
  return <p>back to {useSettingsReturnPath(inSettings, "/")}</p>;
}

function open(address: string) {
  cleanup();
  render(
    <MemoryRouter initialEntries={[address]}>
      <Shell inSettings={address.startsWith("/settings")} />
    </MemoryRouter>,
  );
}

afterEach(cleanup);

it("leads out of settings to the last page of the same profile only", () => {
  open("/catalog?q=surprise+party");
  open("/settings/profiles");
  expect(screen.getByText("back to /catalog?q=surprise+party")).toBeInTheDocument();

  // Settings > Profiles switches the profile without leaving settings.
  profileId = "ben";
  open("/settings/profiles");
  expect(screen.getByText("back to /")).toBeInTheDocument();
});
