// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { ProfileRequestContextSnapshot } from "@/api/client";
import type { AdminUser } from "@/api/types";
import { AdminUserPasswordResetDialog } from "./AdminUserPasswordResetDialog";

const issue = vi.hoisted(() => vi.fn());
const copy = vi.hoisted(() => vi.fn());
const read = vi.hoisted(() => vi.fn());
const update = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/adminUsers", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/adminUsers")>("@/api/v2/adminUsers")),
  issueAdminPasswordReset: issue,
  getAdminUser: read,
  updateAdminUser: update,
}));
vi.mock("@/lib/clipboard", () => ({ copyTextToClipboard: copy }));
// The Silo app sentence asks the server whether app keys are on.
vi.mock("@/components/appKeys/SignsBackInNote", () => ({ SignsBackInNote: () => null }));

const user = {
  id: 7,
  username: "sample",
  email: "sample@example.test",
  enabled: true,
  password_login: true,
} as AdminUser;
const context = { profileId: "owner" } as unknown as ProfileRequestContextSnapshot;

function mount() {
  return render(
    <MemoryRouter>
      <QueryClientProvider client={new QueryClient()}>
        <AdminUserPasswordResetDialog
          user={user}
          emailAvailable
          linkAvailable
          profileContext={context}
          onClose={vi.fn()}
        />
      </QueryClientProvider>
    </MemoryRouter>,
  );
}

beforeEach(() => {
  copy.mockResolvedValue(undefined);
  read.mockResolvedValue({ user, etag: '"fresh"', profileContext: context });
  update.mockResolvedValue(undefined);
});
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

it("sets a temporary password the account must replace, with a fresh validator", async () => {
  const ui = userEvent.setup();
  mount();
  await ui.click(screen.getByRole("radio", { name: "Set a temporary password" }));
  const setPassword = screen.getByRole("button", { name: "Set password" });
  expect(setPassword).toBeDisabled();
  const input = screen.getByLabelText("Temporary password");
  await ui.type(input, "short");
  expect(setPassword).toBeDisabled();
  await ui.type(input, "-enough");
  expect(screen.getByRole("checkbox", { name: /must choose a new one/ })).toBeChecked();
  await ui.click(setPassword);

  expect(await screen.findByRole("status")).toHaveTextContent(
    "Password set. sample is signed out everywhere. They must choose a new one at next sign-in.",
  );
  expect(read).toHaveBeenCalledWith(7, context);
  expect(update).toHaveBeenCalledWith(
    { user, etag: '"fresh"', profileContext: context },
    { password: "short-enough", require_password_change: true },
  );
  expect(screen.getByRole("button", { name: "Done" })).toBeInTheDocument();
});
