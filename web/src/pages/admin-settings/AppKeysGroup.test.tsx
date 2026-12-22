// @vitest-environment jsdom
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import {
  setAccessToken,
  setProfileId,
  setProfileToken,
  StaleApiRequestContextError,
} from "@/api/client";
import { v2, V2ProblemError } from "@/api/v2/request";
import { SettingsWrittenSessionEndedError } from "@/hooks/queries/admin/settings";
import type { AccountAtRisk } from "@/hooks/queries/admin/signInRisk";

import { AppKeysGroup } from "./AppKeysGroup";

const mocks = vi.hoisted(() => ({
  clearLoginSession: vi.fn(),
  links: true,
  toastSuccess: vi.fn(),
  toastError: vi.fn(),
}));

vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ clearLoginSession: mocks.clearLoginSession }),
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
    data: { sign_in_links: mocks.links, sign_in_link_email: false },
  }),
}));
vi.mock("sonner", () => ({
  toast: { success: mocks.toastSuccess, error: mocks.toastError },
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
let ownSessionByKey: boolean;
let ownSessionFails: boolean;
type Apply = (values: Record<string, string>) => Promise<unknown>;
let apply: ReturnType<typeof vi.fn<Apply>>;

beforeEach(() => {
  mocks.links = true;
  setAccessToken("account");
  setProfileId("owner");
  setProfileToken(null);
  atRiskReads = 0;
  atRiskAnswers = [[]];
  ownSessionByKey = false;
  ownSessionFails = false;
  apply = vi.fn<Apply>().mockResolvedValue(undefined);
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
        if (ownSessionFails) return Promise.reject(problem("internal_error", 500));
        return Promise.resolve({
          items: [],
          page: { has_more: false },
          current_session: { id: "s", device_key_id: ownSessionByKey ? "key" : null },
        });
      case "POST /api/v2/admin/users/{user_id}/sign-in-links":
        return Promise.resolve({
          url: "https://silo.example.test/sign-in-link#t",
          expires_at: LATER,
          delivery_status: "not_requested",
        });
    }
    return Promise.reject(new Error(`unexpected ${op}`));
  }) as never);
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

function mount({ on = true, localLoginOn = true } = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={["/admin/settings/sign-in"]}>
        <Routes>
          <Route path="/login" element={<p>Sign-in page</p>} />
          <Route
            path="*"
            element={<AppKeysGroup on={on} localLoginOn={localLoginOn} apply={apply} />}
          />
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
  it("does not offer a recovery link without a public server URL", async () => {
    mocks.links = false;
    atRiskAnswers = [[person(5)]];
    mount();
    const dialog = await openOff(userEvent.setup());
    await within(dialog).findByText("person5");
    expect(within(dialog).queryByRole("button", { name: /Create a sign-in link/ })).toBeNull();
    expect(turnOffButton(dialog)).toBeDisabled();
  });
  it("offers links only for accounts allowed local sign-in", async () => {
    atRiskAnswers = [[person(5), person(8)]];
    mount();
    const dialog = await openOff(userEvent.setup());
    await within(dialog).findByRole("button", { name: "Create a sign-in link for person5" });
    expect(
      within(dialog).queryByRole("button", { name: "Create a sign-in link for person8" }),
    ).toBeNull();
  });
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

  it("enables Turn off once a link is made for the last account without one, and turns off", async () => {
    const user = userEvent.setup();
    atRiskAnswers = [[person(5)], [person(5, { sign_in_link_expires_at: LATER })]];
    mount();
    const dialog = await openOff(user);
    await user.click(
      await within(dialog).findByRole("button", { name: "Create a sign-in link for person5" }),
    );

    const linkDialog = await screen.findByRole("dialog", { name: "Sign-in link for person5" });
    expect(await within(linkDialog).findByText(/a code for the Silo app/)).toBeVisible();
    await user.click(within(linkDialog).getByRole("button", { name: "Create link" }));
    await user.click(await within(linkDialog).findByRole("button", { name: "Done" }));

    await waitFor(() => expect(turnOffButton(dialog)).toBeEnabled());
    expect(within(dialog).getByText(/^Sign-in link ready until/)).toBeInTheDocument();
    await user.click(turnOffButton(dialog));

    expect(apply).toHaveBeenCalledWith({ "auth.app_key_sign_in": "false" });
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(mocks.toastSuccess).toHaveBeenCalledWith(
      "Sign in with the Silo app is off. Devices that used it are signed out.",
    );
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

  it("reads the list again and says why when the server refuses because a link was used or expired", async () => {
    const user = userEvent.setup();
    atRiskAnswers = [[person(5, { sign_in_link_expires_at: LATER })], [person(5)]];
    apply.mockRejectedValue(problem("last_sign_in_method", 409));
    mount();
    const dialog = await openOff(user);
    await waitFor(() => expect(turnOffButton(dialog)).toBeEnabled());
    await user.click(turnOffButton(dialog));

    expect(await within(dialog).findByRole("alert")).toHaveTextContent(
      "Someone’s sign-in changed in the meantime: a link was used or expired, or someone new now signs in only with the Silo app.",
    );
    await waitFor(() => expect(atRiskReads).toBe(2));
    expect(
      await within(dialog).findByRole("button", { name: "Create a sign-in link for person5" }),
    ).toBeInTheDocument();
    expect(turnOffButton(dialog)).toBeDisabled();
    expect(mocks.toastError).not.toHaveBeenCalled();
  });

  it("shows the owner's refusal as what it is, not as something to retry", async () => {
    const user = userEvent.setup();
    apply.mockRejectedValue(
      problem("permission_denied", 403, "Only the server owner can change the owner account"),
    );
    mount();
    const dialog = await openOff(user);
    await waitFor(() => expect(turnOffButton(dialog)).toBeEnabled());
    await user.click(turnOffButton(dialog));

    expect(await within(dialog).findByRole("alert")).toHaveTextContent(
      "The server owner is signed in with the Silo app right now.",
    );
    expect(turnOffButton(dialog)).toBeDisabled();
    expect(within(dialog).queryByRole("button", { name: "Retry" })).toBeNull();
  });

  it.each([
    ["another 403 (a lost admin role)", problem("permission_denied", 403, "Admin access required")],
    ["a locked profile", problem("profile_verification_required", 403)],
  ])("doesn't take %s for the owner's refusal", async (_case, refusal) => {
    const user = userEvent.setup();
    apply.mockRejectedValue(refusal);
    mount();
    const dialog = await openOff(user);
    await waitFor(() => expect(turnOffButton(dialog)).toBeEnabled());
    await user.click(turnOffButton(dialog));

    expect(await within(dialog).findByRole("alert")).toHaveTextContent(refusal.message);
    expect(within(dialog).queryByText(/The server owner is signed in/)).toBeNull();
    expect(turnOffButton(dialog)).toBeEnabled();
  });

  it("reads the settings again on a 412 and says so, instead of a retry that fails again", async () => {
    const user = userEvent.setup();
    const invalidate = vi.spyOn(QueryClient.prototype, "invalidateQueries");
    apply.mockRejectedValue(problem("precondition_failed", 412));
    mount();
    const dialog = await openOff(user);
    await waitFor(() => expect(turnOffButton(dialog)).toBeEnabled());
    await user.click(turnOffButton(dialog));

    expect(await within(dialog).findByRole("alert")).toHaveTextContent(
      "The settings changed elsewhere since this page loaded.",
    );
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ["admin", "serverSettings"] });
    expect(turnOffButton(dialog)).toBeEnabled();
    invalidate.mockRestore();
  });

  it("reports the switch as off when the write went through but the own-session check had failed", async () => {
    const user = userEvent.setup();
    ownSessionFails = true;
    apply.mockRejectedValue(new SettingsWrittenSessionEndedError());
    mount();
    const dialog = await openOff(user);
    await waitFor(() => expect(turnOffButton(dialog)).toBeEnabled());
    await user.click(turnOffButton(dialog));

    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(mocks.toastSuccess).toHaveBeenCalledWith(
      "Sign in with the Silo app is off. Devices that used it are signed out.",
    );
    expect(within(document.body).queryByText(/Couldn’t change this setting/)).toBeNull();
  });

  it("offers no sign-in link where password sign-in is off, and says what to do instead", async () => {
    const user = userEvent.setup();
    atRiskAnswers = [[person(5), person(7, { break_glass: true })]];
    mount({ localLoginOn: false });
    const dialog = await openOff(user);

    expect(
      await within(dialog).findByText(/this account can’t use a sign-in link/),
    ).toBeInTheDocument();
    expect(
      within(dialog).getByRole("link", { name: "Link a sign-in provider account" }),
    ).toHaveAttribute("href", "/admin/users/5?tab=sign-in");
    expect(
      within(dialog).queryByRole("button", { name: "Create a sign-in link for person5" }),
    ).toBeNull();
    // A break-glass account's link still signs it in.
    expect(
      within(dialog).getByRole("button", { name: "Create a sign-in link for person7" }),
    ).toBeInTheDocument();
    // The text around the list says the same as the rows.
    expect(
      within(dialog).getByText(/only a break-glass administrator can use a sign-in link/),
    ).toBeInTheDocument();
    expect(
      within(dialog).getByText(
        "Turn off becomes available once every account above has a sign-in link or a sign-in provider account.",
      ),
    ).toBeInTheDocument();
    expect(within(dialog).queryByText(/so they can set a password/)).toBeNull();
  });

  it.each([
    ["the write answers", () => apply.mockResolvedValue(undefined)],
    [
      "the 401 after the write drops the session first",
      () => apply.mockRejectedValue(new SettingsWrittenSessionEndedError()),
    ],
  ])(
    "warns a session the app opened that it ends too, then goes to sign-in when %s",
    async (_case, arrange) => {
      const user = userEvent.setup();
      ownSessionByKey = true;
      arrange();
      mount();
      const dialog = await openOff(user);

      expect(
        await within(dialog).findByText(/You’re signed in here with the Silo app/),
      ).toBeInTheDocument();
      await waitFor(() => expect(turnOffButton(dialog)).toBeEnabled());
      await user.click(turnOffButton(dialog));

      expect(await screen.findByText("Sign-in page")).toBeInTheDocument();
      expect(mocks.clearLoginSession).toHaveBeenCalledTimes(1);
      expect(apply).toHaveBeenCalledTimes(1);
      expect(mocks.toastError).not.toHaveBeenCalled();
      expect(mocks.toastSuccess).not.toHaveBeenCalled();
    },
  );

  it.each([
    ["a 401 to the write itself", () => problem("invalid_token", 401)],
    ["a request that was never sent", () => new StaleApiRequestContextError()],
  ])(
    "keeps a session the app opened signed in when the write changed nothing: %s",
    async (_case, refusal) => {
      const user = userEvent.setup();
      ownSessionByKey = true;
      apply.mockRejectedValue(refusal());
      mount();
      const dialog = await openOff(user);
      await waitFor(() => expect(turnOffButton(dialog)).toBeEnabled());
      await user.click(turnOffButton(dialog));

      expect(await within(dialog).findByRole("alert")).toBeInTheDocument();
      expect(mocks.clearLoginSession).not.toHaveBeenCalled();
      expect(screen.queryByText("Sign-in page")).toBeNull();
    },
  );
});

describe("while Silo app sign-in is off", () => {
  it("lists who hasn't got back in, with each link's state", async () => {
    atRiskAnswers = [[person(5), person(6, { sign_in_link_expires_at: LATER })]];
    mount({ on: false });

    expect(await screen.findByText("2 people haven’t got back in yet")).toBeInTheDocument();
    expect(screen.getByText("No live sign-in link")).toBeInTheDocument();
    expect(screen.getByText(/^Sign-in link ready until/)).toBeInTheDocument();
    for (const id of [5, 6]) {
      expect(
        screen.getByRole("button", { name: `Make another sign-in link for person${id}` }),
      ).toBeInTheDocument();
    }
  });

  it("says what to do instead of a sign-in link while password sign-in is off too", async () => {
    atRiskAnswers = [[person(5)]];
    mount({ on: false, localLoginOn: false });

    expect(
      await screen.findByText(/Password sign-in is off, so each needs a sign-in provider account/),
    ).toBeInTheDocument();
    expect(screen.queryByText(/which a sign-in link lets the person set/)).toBeNull();
  });

  it("reads the settings again when turning on meets a 412", async () => {
    const user = userEvent.setup();
    const invalidate = vi.spyOn(QueryClient.prototype, "invalidateQueries");
    apply.mockRejectedValue(problem("precondition_failed", 412));
    mount({ on: false });
    await user.click(appSwitch());
    const dialog = await screen.findByRole("alertdialog");
    await user.click(within(dialog).getByRole("button", { name: "Turn on" }));

    expect(await within(dialog).findByRole("alert")).toHaveTextContent(
      "The settings changed elsewhere since this page loaded.",
    );
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ["admin", "serverSettings"] });
    invalidate.mockRestore();
  });

  it("turns it back on after one confirmation", async () => {
    const user = userEvent.setup();
    mount({ on: false });
    await user.click(appSwitch());
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText(/sign back in by themselves/)).toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "Turn on" }));

    expect(apply).toHaveBeenCalledWith({ "auth.app_key_sign_in": "true" });
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(mocks.toastSuccess).toHaveBeenCalledWith("Sign in with the Silo app is on.");
  });
});
