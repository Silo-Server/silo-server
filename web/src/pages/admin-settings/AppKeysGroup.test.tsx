// @vitest-environment jsdom
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import { v2, V2ProblemError } from "@/api/v2/request";
import type { AccountAtRisk } from "@/hooks/queries/admin/signInRisk";

import { AppKeysGroup } from "./AppKeysGroup";

vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ clearLoginSession: vi.fn() }),
}));
vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminUsers: () => ({
    data: [5, 6, 7, 8].map((id) => ({
      id,
      enabled: true,
      local_password_allowed: id !== 8,
      role: "user",
    })),
  }),
  useAdminUserCapabilities: () => ({
    data: { sign_in_links: true, sign_in_link_email: false },
  }),
}));
vi.mock("sonner", () => ({
  toast: { success: vi.fn(), error: vi.fn() },
}));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));

const LATER = "2030-01-01T12:00:00Z";

function person(id: number, overrides: Partial<AccountAtRisk> = {}): AccountAtRisk {
  return {
    id: String(id),
    username: `person${id}`,
    role: "user",
    is_owner: false,
    break_glass: false,
    has_password: false,
    sign_in_link_expires_at: null,
    ...overrides,
  };
}

function problem(type: string, status: number, detail = `raw ${type}`) {
  return new V2ProblemError("op", {
    type: `https://siloserver.org/docs/api/v2/problems/${type}`,
    title: type,
    status,
    detail,
  } as never);
}

/** Each read of the list answers the next entry; the last one repeats. */
let atRiskAnswers: Array<AccountAtRisk[] | Error | Promise<AccountAtRisk[]>>;
let atRiskReads: number;

beforeEach(() => {
  setAccessToken("account");
  setProfileId("owner");
  setProfileToken(null);
  atRiskReads = 0;
  atRiskAnswers = [[]];
  vi.mocked(v2).mockImplementation(((op: string) => {
    switch (op) {
      case "GET /api/v2/auth/keys/capability":
        return Promise.resolve({ state: "available", app_codes: true });
      case "GET /api/v2/admin/sign-in/accounts-at-risk": {
        const answer = atRiskAnswers[Math.min(atRiskReads, atRiskAnswers.length - 1)]!;
        atRiskReads++;
        if (answer instanceof Error) return Promise.reject(answer);
        return Promise.resolve(answer).then((items) => ({ items }));
      }
      case "GET /api/v2/auth/sessions":
        return Promise.resolve({
          items: [],
          page: { has_more: false },
          current_session: { id: "s", device_key_id: null },
        });
    }
    return Promise.reject(new Error(`unexpected ${op}`));
  }) as never);
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

function mount() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={["/admin/settings/sign-in"]}>
        <Routes>
          <Route path="/login" element={<p>Sign-in page</p>} />
          <Route path="*" element={<AppKeysGroup on localLoginOn apply={vi.fn()} />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

const appSwitch = () => screen.getByRole("switch", { name: "Sign in with the Silo app" });
const turnOffButton = (dialog: HTMLElement) =>
  within(dialog).getByRole("button", { name: "Turn off" });

async function openOff(user: ReturnType<typeof userEvent.setup>) {
  await user.click(appSwitch());
  return screen.findByRole("alertdialog");
}

describe("turning Silo app sign-in off", () => {
  it("lists who signs in only with the app and won't turn off until each has a live link", async () => {
    const user = userEvent.setup();
    atRiskAnswers = [[person(5), person(6, { sign_in_link_expires_at: LATER })]];
    mount();
    const dialog = await openOff(user);

    expect(
      await within(dialog).findByText(/2 accounts sign in only with the Silo app\./),
    ).toBeInTheDocument();
    expect(within(dialog).getByRole("link", { name: "person5" })).toHaveAttribute(
      "href",
      "/admin/users/5?tab=sign-in",
    );
    expect(
      within(dialog).getByRole("button", { name: "Create a sign-in link for person5" }),
    ).toBeInTheDocument();
    expect(within(dialog).getByText(/^Sign-in link ready until/)).toBeInTheDocument();
    expect(
      within(dialog).getByRole("button", { name: "Make another sign-in link for person6" }),
    ).toBeInTheDocument();
    expect(
      within(dialog).getByText(
        "Turn off becomes available once every account above has a sign-in link.",
      ),
    ).toBeInTheDocument();
    expect(turnOffButton(dialog)).toBeDisabled();
    // What it does and doesn't end, before anyone confirms.
    expect(
      within(dialog).getByText(
        "Turning this off will sign out every device signed in with the Silo app.",
      ),
    ).toBeInTheDocument();
    expect(
      within(dialog).getByRole("link", { name: "end that account’s sessions" }),
    ).toHaveAttribute("href", "/admin/users");
  });

  it("keeps Turn off disabled while the list loads and after it fails, then retries", async () => {
    const user = userEvent.setup();
    let fail!: (error: Error) => void;
    atRiskAnswers = [new Promise((_, reject) => (fail = reject)), []];
    mount();
    const dialog = await openOff(user);

    expect(
      within(dialog).getByRole("status", {
        name: "",
      }),
    ).toHaveTextContent("Checking which accounts sign in only with the Silo app…");
    expect(turnOffButton(dialog)).toBeDisabled();

    fail(problem("internal_error", 500));
    expect(
      await within(dialog).findByText(
        "Couldn’t check which accounts sign in only with the Silo app, so it can’t be turned off yet.",
      ),
    ).toBeInTheDocument();
    // A failed read is not an empty list.
    expect(within(dialog).queryByText("Every account has another way to sign in.")).toBeNull();
    expect(turnOffButton(dialog)).toBeDisabled();

    await user.click(within(dialog).getByRole("button", { name: "Retry" }));
    expect(
      await within(dialog).findByText("Every account has another way to sign in."),
    ).toBeInTheDocument();
    await waitFor(() => expect(turnOffButton(dialog)).toBeEnabled());
  });
});
