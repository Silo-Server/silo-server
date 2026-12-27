import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes, useLocation } from "react-router";
import { beforeEach, expect, it, vi } from "vitest";

import SetupWizard from "./SetupWizard";

const { auth, listProfiles } = vi.hoisted(() => ({
  auth: {
    user: null as { id: number; role: string } | null,
    profile: null as { id: string; is_primary: boolean } | null,
    loading: false,
    setupLoading: false,
    setupRequired: false,
    selectProfile: vi.fn(),
  },
  listProfiles: vi.fn(),
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => auth }));
vi.mock("@/hooks/queries/profiles", () => ({ listProfiles }));
vi.mock("@/hooks/useDocumentTitle", () => ({ useDocumentTitle: () => {} }));
vi.mock("@/i18n", async (original) => ({
  ...(await original<typeof import("@/i18n")>()),
  useAdminMessages: () => true,
}));

function Address() {
  const { pathname, search } = useLocation();
  return <p data-testid="address">{pathname + search}</p>;
}

function open(address: string) {
  render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter initialEntries={[address]}>
        <Routes>
          <Route path="/setup" element={<SetupWizard />} />
          <Route path="*" element={<Address />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

const kid = { id: "kid", is_primary: false, has_pin: false };

beforeEach(() => {
  auth.selectProfile.mockReset();
  auth.profile = kid;
});

it("doesn't move someone who isn't an admin to the account's main profile", async () => {
  auth.user = { id: 2, role: "user" };
  listProfiles.mockResolvedValue({ profiles: [kid, { ...kid, id: "main", is_primary: true }] });
  open("/setup");
  expect((await screen.findByTestId("address")).textContent).toBe("/profiles");
  expect(listProfiles).not.toHaveBeenCalled();
  expect(auth.selectProfile).not.toHaveBeenCalled();
});

it("comes back to the same step after the main profile's PIN", async () => {
  auth.user = { id: 1, role: "admin" };
  listProfiles.mockResolvedValue({
    profiles: [kid, { id: "main", is_primary: true, has_pin: true }],
  });
  open("/setup?step=choices");
  expect((await screen.findByTestId("address")).textContent).toBe(
    `/profiles?redirect=${encodeURIComponent("/setup?step=choices")}`,
  );
});
