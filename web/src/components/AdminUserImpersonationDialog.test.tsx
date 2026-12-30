// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";
import type { AdminUser } from "@/api/types";
import { AdminUserImpersonationDialog } from "./AdminUserImpersonationDialog";

const impersonate = vi.hoisted(() => vi.fn());
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ beginImpersonation: vi.fn() }) }));
vi.mock("@/api/v2/adminUsers", () => ({
  captureAdminUserAuthority: () => ({}),
  requireAdminUserAuthority: () => {},
}));
vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminUserCapabilities: () => ({ data: { available: true } }),
  useImpersonateUser: () => ({ isPending: false, mutateAsync: impersonate, reset: vi.fn() }),
}));
afterEach(cleanup);

it("says why nothing happened in the dialog, not on the page behind it", async () => {
  impersonate.mockRejectedValue(new Error("Nothing was changed, because no code was entered."));
  const onError = vi.fn();
  render(
    <MemoryRouter>
      <AdminUserImpersonationDialog
        user={{ id: 7, username: "alice", role: "user", enabled: true } as AdminUser}
        returnPath="/admin/users"
        onClose={vi.fn()}
        onError={onError}
      />
    </MemoryRouter>,
  );
  const dialog = screen.getByRole("alertdialog");
  fireEvent.click(within(dialog).getByRole("button", { name: "View as user" }));
  await waitFor(() => expect(within(dialog).getByText(/no code was entered/)).toBeInTheDocument());
  // The person chose that, so it isn't an error.
  expect(within(dialog).queryByRole("alert")).toBeNull();
  expect(onError).not.toHaveBeenCalledWith(expect.stringContaining("code"));
});
