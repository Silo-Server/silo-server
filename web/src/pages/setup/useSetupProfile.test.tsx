import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { beforeEach, expect, it, vi } from "vitest";

import { useSetupProfile } from "./useSetupProfile";

const { auth, listProfiles } = vi.hoisted(() => ({
  auth: {
    user: { id: 1, role: "admin" },
    profile: null as { is_primary: boolean } | null,
    selectProfile: vi.fn(),
  },
  listProfiles: vi.fn(),
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => auth }));
vi.mock("@/hooks/queries/profiles", () => ({ listProfiles }));

function renderProfile() {
  const client = new QueryClient();
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
  return renderHook(() => useSetupProfile(), { wrapper }).result;
}

beforeEach(() => {
  auth.profile = null;
  auth.selectProfile.mockReset();
});

const kid = { id: "kid", is_primary: false, has_pin: false };

it("asks for the main profile's PIN rather than use an open profile without admin powers", async () => {
  listProfiles.mockResolvedValue({
    profiles: [kid, { id: "me", is_primary: true, has_pin: true }],
  });
  const result = renderProfile();
  await waitFor(() => expect(result.current.state).toBe("locked"));
  expect(auth.selectProfile).not.toHaveBeenCalled();
});

it("moves from another profile to the open main one", async () => {
  auth.profile = kid;
  const main = { id: "me", is_primary: true, has_pin: false };
  listProfiles.mockResolvedValue({ profiles: [kid, main] });
  const result = renderProfile();
  await waitFor(() => expect(auth.selectProfile).toHaveBeenCalledWith(main));
  expect(result.current.state).toBe("loading");
});
