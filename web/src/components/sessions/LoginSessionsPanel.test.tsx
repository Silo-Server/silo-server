// @vitest-environment jsdom
import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { LoginSessionsPanel } from "./LoginSessionsPanel";

const listedSession = {
  id: "one",
  device_name: "Chrome/1 Windows",
  created_at: "2026-10-05T00:00:00Z",
  expires_at: "2026-11-05T00:00:00Z",
  ip_address: "",
  last_seen_at: null,
  current: false,
};
const mocks = vi.hoisted(() => ({
  revoke: vi.fn(),
  all: vi.fn(),
  clear: vi.fn(),
  sessions: [] as unknown[],
  impersonating: false,
  pending: false,
  capability: "available" as string | undefined,
}));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ clearLoginSession: mocks.clear, isImpersonating: mocks.impersonating }),
}));
vi.mock("@/hooks/queries/appKeySession", () => ({
  useAppKeyCapability: () => ({
    data: mocks.capability ? { state: mocks.capability } : undefined,
  }),
}));
// The Silo app sentence asks the server whether app keys are on.
vi.mock("@/components/appKeys/SignsBackInNote", () => ({ SignsBackInNote: () => null }));
vi.mock("@/hooks/queries/loginSessions", () => ({
  useLoginSessions: () => ({
    query: {
      isPending: false,
      isError: false,
      isFetching: false,
      hasNextPage: false,
      refetch: vi.fn(),
    },
    sessions: mocks.sessions,
    reducedIds: new Set(),
    currentSession: null,
    revoke: { isPending: mocks.pending, mutateAsync: mocks.revoke },
    revokeAll: { isPending: false, mutateAsync: mocks.all },
  }),
}));
beforeEach(() => {
  mocks.revoke.mockReset();
  mocks.all.mockReset();
  mocks.clear.mockReset();
  mocks.sessions = [listedSession];
  mocks.impersonating = false;
  mocks.pending = false;
  mocks.capability = "available";
  sessionStorage.clear();
});
afterEach(cleanup);
it("keeps failed revocation open and requires an explicit retry", async () => {
  mocks.revoke
    .mockRejectedValueOnce(new Error("Server unavailable"))
    .mockResolvedValueOnce(undefined);
  const user = userEvent.setup();
  render(
    <MemoryRouter>
      <LoginSessionsPanel />
    </MemoryRouter>,
  );
  await user.click(screen.getByRole("button", { name: "Sign out Chrome on Windows" }));
  await user.click(
    within(screen.getByRole("alertdialog")).getByRole("button", { name: "Sign out" }),
  );
  expect(await screen.findByRole("alert")).toHaveTextContent("Server unavailable");
  expect(screen.getByRole("alertdialog")).toBeInTheDocument();
  expect(mocks.revoke).toHaveBeenCalledTimes(1);
  await user.click(
    within(screen.getByRole("alertdialog")).getByRole("button", { name: "Sign out" }),
  );
  expect(mocks.revoke).toHaveBeenCalledTimes(2);
  expect(mocks.clear).not.toHaveBeenCalled();
});
it("names the selected account before revoking every session", async () => {
  const user = userEvent.setup();
  render(
    <MemoryRouter>
      <LoginSessionsPanel adminUser={{ id: 7, username: "admin2" }} />
    </MemoryRouter>,
  );
  await user.click(screen.getByRole("button", { name: "Sign out everywhere" }));
  const dialog = screen.getByRole("alertdialog");
  expect(dialog).toHaveTextContent("Sign admin2 out everywhere?");
  await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
  expect(mocks.all).not.toHaveBeenCalled();
});
