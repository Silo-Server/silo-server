// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId } from "@/api/client";
import type { AdminUser } from "@/api/types";
import { v2 } from "@/api/v2/request";
import { refusal } from "@/test/secondFactorProblem";
import { AdminUserTwoStep } from "./AdminUserTwoStep";

vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { id: 1 } }) }));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));

const onDone = vi.fn();
const RESET = { name: "Reset two-step sign-in" };

beforeEach(() => {
  setAccessToken("account");
  setProfileId("owner");
  vi.mocked(v2)
    .mockReset()
    .mockResolvedValue({ delivery_status: "sent" } as never);
  onDone.mockReset();
});
afterEach(cleanup);

function mount({
  id = 7,
  enrolled = true,
  manageable = true,
  owner = false,
}: { id?: number; enrolled?: boolean; manageable?: boolean; owner?: boolean } = {}) {
  render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter>
        <AdminUserTwoStep
          user={
            {
              id,
              username: "alice",
              is_owner: owner,
              second_factor_enrolled: enrolled,
            } as AdminUser
          }
          manageable={manageable}
          onDone={onDone}
        />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

it.each([
  ["it is off", { enrolled: false }, "Two-step sign-in is off for alice."],
  ["it is the viewer's own account", { id: 1 }, "Change yours in your account settings."],
  ["another admin looks at the owner", { manageable: false, owner: true }, "server owner’s"],
  ["only the owner may", { manageable: false }, "Only the server owner can reset this"],
])("offers no reset when %s", (_, options, text) => {
  mount(options);
  expect(
    screen.getByText(
      (_content, node) => node?.tagName === "P" && !!node.textContent?.includes(text),
    ),
  ).toBeInTheDocument();
  expect(screen.queryByRole("button", RESET)).toBeNull();
});

it("resets only after a confirmation, and reports it once the dialog has let go of focus", async () => {
  onDone.mockImplementation(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  mount();
  fireEvent.click(screen.getByRole("button", RESET));
  const dialog = screen.getByRole("alertdialog");
  expect(v2).not.toHaveBeenCalled();
  fireEvent.click(within(dialog).getByRole("button", RESET));
  await waitFor(() =>
    expect(onDone).toHaveBeenCalledWith(
      "Two-step sign-in was reset for alice. Silo emailed them about it.",
    ),
  );
  expect(v2).toHaveBeenCalledTimes(1);
  expect(v2).toHaveBeenCalledWith(
    "POST /api/v2/admin/users/{user_id}/second-factor/reset",
    expect.objectContaining({ path: { user_id: "7" } }),
  );
});

it("asks the admin to tell the person when no email went out", async () => {
  vi.mocked(v2).mockResolvedValue({ delivery_status: "failed_or_unknown" } as never);
  mount();
  fireEvent.click(screen.getByRole("button", RESET));
  fireEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", RESET));
  await waitFor(() => expect(onDone).toHaveBeenCalledWith(expect.stringMatching(/tell them/)));
});

it("keeps the confirmation open and shows why a reset was refused", async () => {
  vi.mocked(v2).mockRejectedValue(refusal(403, "permission_denied"));
  mount();
  fireEvent.click(screen.getByRole("button", RESET));
  fireEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", RESET));
  expect(await screen.findByRole("alert")).toHaveTextContent(/owner/);
  expect(screen.getByRole("alertdialog")).toBeInTheDocument();
  expect(onDone).not.toHaveBeenCalled();
});
