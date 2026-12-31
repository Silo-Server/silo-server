// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { focusManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryRouter, RouterProvider } from "react-router";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { v2 } from "@/api/v2/request";
import {
  useAddAccountPassword,
  useChangeAccountPassword,
  useUnlinkAccountIdentity,
} from "@/hooks/queries/account";
import { refusal, refusedMember } from "@/test/secondFactorProblem";
import { TwoStepSignInSection } from "./TwoStepSignInSection";

const viewer = vi.hoisted(() => ({ isImpersonating: false, isPrimary: true }));
const toast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({
    user: { id: 1, username: "laura" },
    isImpersonating: viewer.isImpersonating,
  }),
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "p-1", is_primary: viewer.isPrimary } }),
}));
vi.mock("@/hooks/useServerBranding", () => ({ useServerBranding: () => ({ serverName: "Silo" }) }));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("sonner", () => ({ toast }));

const BEGIN = "POST /api/v2/account/second-factor/totp";
const CONFIRM = "POST /api/v2/account/second-factor/totp/confirm";
const REMOVE = "POST /api/v2/account/second-factor/totp/remove";
const RENEW = "POST /api/v2/account/second-factor/recovery-codes";
const CODES = ["J4QK-7M2P-XA9D-3TBN", "AAAA-BBBB-CCCC-DDDD"];
const OFF = {
  enrolled: false,
  can_set_up: true,
  password_sign_in: true,
  recovery_codes_remaining: 0,
};
const ON = {
  enrolled: true,
  can_set_up: true,
  password_sign_in: true,
  totp: { confirmed_at: "2026-10-01T10:00:00.000Z" },
  recovery_codes_remaining: 10,
};
const key = (id: string, label: string) => ({ id, label, scopes: [], created_at: "2026-01-01" });

type Answer = (body: unknown) => unknown;
let answers: Record<string, Answer>;
const calls: Array<{ op: string; body: unknown }> = [];
const bodies = (op: string) => calls.filter((call) => call.op === op).map((call) => call.body);
const refuse = (error: unknown) => () => Promise.reject(error);

class InertResizeObserver implements ResizeObserver {
  observe() {}
  unobserve() {}
  disconnect() {}
}

beforeEach(() => {
  vi.stubGlobal("ResizeObserver", InertResizeObserver);
  viewer.isImpersonating = false;
  viewer.isPrimary = true;
  calls.length = 0;
  answers = {
    "GET /api/v2/auth/second-factor/capability": () => ({
      sign_in: true,
      enrollment: true,
      app_browser_sign_in: true,
    }),
    "GET /api/v2/account/second-factor": () => OFF,
    "GET /api/v2/account/password/capability": () => ({ allowed: true }),
    "GET /api/v2/api-keys": () => ({ items: [], page: {} }),
    [BEGIN]: () => ({
      enrollment_id: "en-1",
      secret: "ABCDEFGHIJKLMNOP",
      otpauth_uri: "otpauth://totp/Silo:laura?secret=ABCDEFGHIJKLMNOP",
      expires_at: "2026-10-01T10:10:00.000Z",
    }),
    [CONFIRM]: () => ({ recovery_codes: CODES, sign_ins_ended: true }),
  };
  vi.mocked(v2).mockImplementation((async (op: string, options?: { body?: unknown }) => {
    calls.push({ op, body: options?.body });
    const answer = answers[op];
    if (!answer) throw new Error(`unexpected ${op}`);
    return answer(options?.body);
  }) as never);
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});

function mount(entry = "/settings/account", beside: ReactNode = null) {
  // The app's own defaults (lib/query-client): nothing is read again without a reason.
  const client = new QueryClient({
    defaultOptions: {
      queries: { retry: false, staleTime: 120_000, refetchOnWindowFocus: false },
    },
  });
  const router = createMemoryRouter(
    [
      {
        path: "/settings/account",
        element: (
          <>
            <TwoStepSignInSection />
            {beside}
          </>
        ),
      },
      { path: "/", element: <p>Home page</p> },
    ],
    { initialEntries: [entry] },
  );
  const view = render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  return { ...view, router };
}
const press = (name: string) => fireEvent.click(screen.getByRole("button", { name }));
const type = (label: string, value: string) =>
  fireEvent.change(screen.getByLabelText(label), { target: { value } });
async function givePassword() {
  await waitFor(() => expect(screen.getByRole("button", { name: "Continue" })).toBeEnabled());
  type("Current password", "secret pw");
  press("Continue");
}
async function reachScan() {
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Set up two-step sign-in" }));
  await givePassword();
  await screen.findByLabelText("6-digit code from the app");
}
function confirmCode(code = "123 456") {
  type("6-digit code from the app", code);
  press("Turn on two-step sign-in");
}

describe("who sees the section", () => {
  it.each([
    [
      "the server doesn't know it",
      () =>
        void (answers["GET /api/v2/auth/second-factor/capability"] = refuse(
          refusal(404, "not_found"),
        )),
    ],
    [
      "the server doesn't offer setups",
      () =>
        void (answers["GET /api/v2/auth/second-factor/capability"] = () => ({
          sign_in: true,
          enrollment: false,
        })),
    ],
    ["an administrator acts as the account", () => void (viewer.isImpersonating = true)],
    [
      "the session is a demo visitor's",
      () =>
        void (answers["GET /api/v2/account/second-factor"] = refuse(
          refusal(403, "permission_denied"),
        )),
    ],
  ])("leaves it out when %s", async (_, arrange) => {
    arrange();
    const { container } = mount();
    // Two turns of the event loop: every read has answered.
    for (let turn = 0; turn < 2; turn += 1) await new Promise((done) => setTimeout(done));
    expect(container).toBeEmptyDOMElement();
  });

  it("still lets an enrolled account turn it off after the server stopped offering it", async () => {
    answers["GET /api/v2/auth/second-factor/capability"] = () => ({
      sign_in: true,
      enrollment: false,
    });
    answers["GET /api/v2/account/second-factor"] = () => ON;
    mount();
    expect(await screen.findByRole("button", { name: "Turn off" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Use a different app" })).toBeNull();
  });

  it("sends other profiles to the main one", async () => {
    viewer.isPrimary = false;
    mount();
    expect(await screen.findByText(/Switch to the main profile/)).toBeInTheDocument();
    expect(bodies("GET /api/v2/account/second-factor")).toHaveLength(0);
  });

  it.each([
    ["explains that an account without a password has no second step", false],
    ["offers it to an account that signs in with a directory password", true],
  ])("%s", async (_, offered) => {
    answers["GET /api/v2/account/password/capability"] = () => ({ allowed: false });
    answers["GET /api/v2/account/second-factor"] = () => ({ ...OFF, can_set_up: offered });
    mount();
    expect(
      await (offered
        ? screen.findByRole("button", { name: "Set up two-step sign-in" })
        : screen.findByText(/doesn’t sign in with a password here/)),
    ).toBeInTheDocument();
  });
});

describe("setting it up", () => {
  it("removes every API key the person left checked, and shows the codes until they are saved", async () => {
    answers["GET /api/v2/api-keys"] = () => ({
      items: [key("k-1", "Backup"), key("k-2", "Dashboard")],
      page: {},
    });
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "Set up two-step sign-in" }));
    const kept = await screen.findByRole("checkbox", { name: "Remove Dashboard" });
    expect(kept).toBeChecked();
    fireEvent.click(kept);
    await givePassword();
    await screen.findByLabelText("6-digit code from the app");
    expect(screen.getByText("ABCD EFGH IJKL MNOP")).toBeInTheDocument();
    confirmCode();

    const dialog = await screen.findByRole("dialog", { name: "Save your recovery codes" });
    expect(bodies(CONFIRM)).toEqual([
      { enrollment_id: "en-1", code: "123456", revoke_api_keys: ["k-1"] },
    ]);
    expect(
      within(dialog)
        .getAllByRole("listitem")
        .map((item) => item.textContent),
    ).toEqual(CODES);
    fireEvent.keyDown(dialog, { key: "Escape" });
    expect(screen.getByRole("dialog")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Done" })).toBeDisabled();
    fireEvent.click(screen.getByRole("checkbox", { name: "I saved these codes" }));
    press("Done");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(toast.success).toHaveBeenCalledWith(
      "Two-step sign-in is on. Your other devices were signed out.",
    );
  });

  describe("when the API keys change after the person went on from the list", () => {
    const list = (...items: ReturnType<typeof key>[]) => {
      answers["GET /api/v2/api-keys"] = () => ({ items, page: {} });
    };

    it.each([
      ["was checked", false],
      ["was unchecked", true],
    ])("shows a new key first; the other one %s", async (_, keep) => {
      list(key("k-1", "Backup"));
      mount();
      fireEvent.click(await screen.findByRole("button", { name: "Set up two-step sign-in" }));
      const backup = await screen.findByRole("checkbox", { name: "Remove Backup" });
      if (keep) fireEvent.click(backup);
      await givePassword();
      await screen.findByLabelText("6-digit code from the app");
      list(key("k-1", "Backup"), key("k-2", "Added since"));
      confirmCode();

      expect(await screen.findByRole("checkbox", { name: "Remove Added since" })).toBeChecked();
      expect(screen.getByRole("alert")).toHaveTextContent("Your API keys changed in the meantime");
      expect(bodies(CONFIRM)).toEqual([]);

      // Seen now, so it goes on with exactly what the list shows.
      await givePassword();
      await screen.findByLabelText("6-digit code from the app");
      confirmCode();
      await screen.findByRole("dialog", { name: "Save your recovery codes" });
      expect(bodies(CONFIRM)).toEqual([
        {
          enrollment_id: "en-1",
          code: "123456",
          revoke_api_keys: keep ? ["k-2"] : ["k-1", "k-2"],
        },
      ]);
    });

    it("shows the list again when a key to remove is gone", async () => {
      list(key("k-1", "Backup"), key("k-2", "Dashboard"));
      answers[CONFIRM] = refuse(refusedMember("body.revoke_api_keys"));
      await reachScan();
      list(key("k-1", "Backup"));
      confirmCode();
      expect(await screen.findByRole("checkbox", { name: "Remove Backup" })).toBeChecked();
      expect(bodies(CONFIRM)).toMatchObject([{ revoke_api_keys: ["k-1", "k-2"] }]);
      await waitFor(() =>
        expect(screen.queryByRole("checkbox", { name: "Remove Dashboard" })).toBeNull(),
      );
    });

    it("turns nothing on while the keys can't be read again", async () => {
      await reachScan();
      answers["GET /api/v2/api-keys"] = refuse(new Error("down"));
      confirmCode();
      expect(await screen.findByRole("alert")).toHaveTextContent("Silo couldn’t finish that.");
      expect(bodies(CONFIRM)).toEqual([]);
      list();
      confirmCode();
      await screen.findByRole("dialog", { name: "Save your recovery codes" });
    });
  });

  it("doesn't go on without knowing the API keys", async () => {
    answers["GET /api/v2/api-keys"] = refuse(new Error("down"));
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "Set up two-step sign-in" }));
    expect(await screen.findByText(/couldn’t load your API keys/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Continue" })).toBeDisabled();
  });

  it.each([
    ["a wrong password", refusedMember("body.current_password"), "That isn’t your password."],
    ["too many tries", refusal(429, "rate_limited", {}, 60), "Too many tries. Try again at "],
    ["a server that stopped offering it", refusal(409, "capability_disabled"), "can’t be set up"],
  ])("explains %s at the password", async (_, error, text) => {
    answers[BEGIN] = refuse(error);
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "Set up two-step sign-in" }));
    await givePassword();
    expect(await screen.findByRole("alert")).toHaveTextContent(text);
    expect(screen.getByLabelText("Current password")).toHaveFocus();
  });

  it("lets the person try another code after a wrong one", async () => {
    answers[CONFIRM] = refuse(refusedMember("body.code"));
    await reachScan();
    confirmCode();
    expect(await screen.findByRole("alert")).toHaveTextContent("That code didn’t work.");
    answers[CONFIRM] = () => ({ recovery_codes: CODES });
    confirmCode("654321");
    expect(
      await screen.findByRole("dialog", { name: "Save your recovery codes" }),
    ).toBeInTheDocument();
  });

  it("starts again at the password when the setup ran out of time", async () => {
    answers[CONFIRM] = refuse(refusal(404, "not_found"));
    await reachScan();
    confirmCode();
    expect(await screen.findByLabelText("Current password")).toHaveValue("");
    expect(screen.getByRole("alert")).toHaveTextContent("That setup ran out of time");
  });

  it("sends the code once and stays open while it is being checked", async () => {
    answers[CONFIRM] = () => new Promise(() => {});
    await reachScan();
    confirmCode();
    const form = screen.getByLabelText("6-digit code from the app").closest("form")!;
    fireEvent.submit(form);
    await waitFor(() => expect(screen.getByRole("button", { name: "Checking…" })).toBeDisabled());
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" });
    expect(screen.getByRole("dialog")).toBeInTheDocument();
    expect(bodies(CONFIRM)).toHaveLength(1);
  });

  it("asks for new codes when it was turned on but the answer was lost", async () => {
    await reachScan();
    answers[CONFIRM] = () => {
      answers["GET /api/v2/account/second-factor"] = () => ON;
      return Promise.reject(new TypeError("Failed to fetch"));
    };
    confirmCode();
    expect(
      await screen.findByText(/your recovery codes didn’t reach this page/),
    ).toBeInTheDocument();
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.getByRole("button", { name: "Make new recovery codes" })).toBeInTheDocument();
  });
});

describe("changing it", () => {
  const codeNeeded = refusal(403, "second_factor_required", {
    second_factor: { methods: ["totp", "recovery_code"] },
  });
  const needsCode =
    (result: unknown): Answer =>
    (body) =>
      (body as { second_factor?: unknown }).second_factor ? result : Promise.reject(codeNeeded);

  it.each([
    [0, "You have no recovery codes left."],
    [3, "You’re running out of recovery codes."],
  ])("warns with %i recovery codes left", async (left, text) => {
    answers["GET /api/v2/account/second-factor"] = () => ({
      ...ON,
      recovery_codes_remaining: left,
    });
    mount();
    expect(await screen.findByText(new RegExp(text))).toBeInTheDocument();
  });

  it("asks for the password, then a code, to turn it off", async () => {
    answers["GET /api/v2/account/second-factor"] = () => ON;
    answers[REMOVE] = needsCode(undefined);
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "Turn off" }));
    type("Current password", "secret pw");
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Turn off" }));
    fireEvent.change(await screen.findByLabelText("6-digit code"), { target: { value: "123456" } });
    press("Continue");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(bodies(REMOVE)).toEqual([
      { current_password: "secret pw" },
      { current_password: "secret pw", second_factor: { method: "totp", code: "123456" } },
    ]);
  });

  it("shows new recovery codes, and keeps the dialog while they are on their way", async () => {
    answers["GET /api/v2/account/second-factor"] = () => ON;
    let arrive!: (value: unknown) => void;
    answers[RENEW] = needsCode(new Promise((resolve) => (arrive = resolve)));
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "Make new recovery codes" }));
    await givePassword();
    fireEvent.change(await screen.findByLabelText("6-digit code"), { target: { value: "123456" } });
    press("Continue");
    await waitFor(() => expect(bodies(RENEW)).toHaveLength(2));
    press("Cancel");
    arrive({ recovery_codes: CODES });
    expect(await screen.findByText(CODES[0]!)).toBeInTheDocument();
  });

  it("replaces the app without touching API keys or recovery codes", async () => {
    answers["GET /api/v2/account/second-factor"] = () => ON;
    answers[CONFIRM] = () => ({ recovery_codes: [] });
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "Use a different app" }));
    expect(screen.queryByText("When you turn it on")).toBeNull();
    await givePassword();
    await screen.findByLabelText("6-digit code from the app");
    type("6-digit code from the app", "123456");
    press("Switch to this app");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(bodies(CONFIRM)).toEqual([{ enrollment_id: "en-1", code: "123456" }]);
    expect(bodies("GET /api/v2/api-keys")).toHaveLength(0);
  });
});

it.each([
  ["some", 4, /Your recovery codes stay the same/],
  ["no", 0, /After that, make new recovery codes/],
])(
  "doesn't call an app it can't check a working one, with %s codes left",
  async (_, left, text) => {
    answers["GET /api/v2/account/second-factor"] = () => ({
      ...ON,
      totp: undefined,
      recovery_codes_remaining: left,
    });
    mount("/settings/account?two-step=app");
    const dialog = await screen.findByRole("dialog", { name: "Use a different authenticator app" });
    expect(dialog).toHaveTextContent(text);
    expect(dialog).not.toHaveTextContent(/keeps working/);
  },
);

const soon = () => new Date(Date.now() + 9 * 60_000).toISOString();

describe("keeping it current", () => {
  function Changes() {
    const add = useAddAccountPassword();
    const change = useChangeAccountPassword();
    const unlink = useUnlinkAccountIdentity();
    return (
      <>
        <button onClick={() => add.mutate({ new_password: "pw" })}>add a password</button>
        <button onClick={() => change.mutate({ current_password: "a", new_password: "b" })}>
          change the password
        </button>
        <button onClick={() => unlink.mutate("id-1")}>disconnect</button>
      </>
    );
  }

  it.each(["add a password", "change the password", "disconnect"])(
    "reads the state again after: %s",
    async (action) => {
      for (const op of [
        "POST /api/v2/account/password/add",
        "POST /api/v2/account/password",
        "DELETE /api/v2/account/identities/{id}",
      ]) {
        answers[op] = () => undefined;
      }
      answers["GET /api/v2/account/password/capability"] = () => ({ allowed: false });
      answers["GET /api/v2/account/second-factor"] = () => ({ ...OFF, can_set_up: false });
      mount(undefined, <Changes />);
      await screen.findByText(/doesn’t sign in with a password here/);
      answers["GET /api/v2/account/second-factor"] = () => OFF;
      press(action);
      expect(
        await screen.findByRole("button", { name: "Set up two-step sign-in" }),
      ).toBeInTheDocument();
    },
  );

  it("reads the state again when the person comes back to the page", async () => {
    mount();
    await screen.findByRole("button", { name: "Set up two-step sign-in" });
    answers["GET /api/v2/account/second-factor"] = () => ON;
    act(() => {
      focusManager.setFocused(false);
      focusManager.setFocused(true);
    });
    expect(await screen.findByText("Two-step sign-in is on.")).toBeInTheDocument();
    focusManager.setFocused(undefined);
  });
});

describe("leaving while the recovery codes could be lost", () => {
  it("asks before going back from the shown codes", async () => {
    const { router } = mount();
    fireEvent.click(await screen.findByRole("button", { name: "Set up two-step sign-in" }));
    await givePassword();
    await screen.findByLabelText("6-digit code from the app");
    confirmCode();
    await screen.findByRole("dialog", { name: "Save your recovery codes" });

    await act(() => router.navigate("/"));
    const question = screen.getByRole("alertdialog", { name: "Leave this page?" });
    fireEvent.click(within(question).getByRole("button", { name: "Cancel" }));
    expect(await screen.findByText(CODES[0]!)).toBeInTheDocument();

    await act(() => router.navigate("/"));
    press("Leave");
    expect(await screen.findByText("Home page")).toBeInTheDocument();
  });

  it.each([
    ["setting it up", CONFIRM, OFF],
    ["making new codes", RENEW, ON],
  ])("asks while the codes are on their way: %s", async (_, op, state) => {
    answers["GET /api/v2/account/second-factor"] = () => state;
    answers[op] = () => new Promise(() => {});
    const { router } = mount();
    if (op === RENEW) {
      fireEvent.click(await screen.findByRole("button", { name: "Make new recovery codes" }));
      await givePassword();
    } else {
      fireEvent.click(await screen.findByRole("button", { name: "Set up two-step sign-in" }));
      await givePassword();
      await screen.findByLabelText("6-digit code from the app");
      confirmCode();
    }
    await waitFor(() => expect(bodies(op)).toHaveLength(1));
    await act(() => router.navigate("/"));
    expect(screen.getByRole("alertdialog", { name: "Leave this page?" })).toBeInTheDocument();
    expect(screen.queryByText("Home page")).toBeNull();
  });

  it("doesn't let a double tap on Done press the button underneath", async () => {
    answers["GET /api/v2/account/second-factor"] = () => ON;
    answers[RENEW] = () => ({ recovery_codes: CODES });
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "Make new recovery codes" }));
    await givePassword();
    fireEvent.click(await screen.findByRole("checkbox", { name: "I saved these codes" }));
    press("Done");
    press("Turn off");
    expect(screen.queryByRole("dialog")).toBeNull();
    await waitFor(() => {
      press("Turn off");
      expect(screen.getByRole("dialog")).toBeInTheDocument();
    });
  });
});

describe("after a recovery code", () => {
  const LAST_USED = { ...ON, recovery_codes_remaining: 0 };

  it("opens the setup of a new app, and asks for no other code", async () => {
    answers["GET /api/v2/account/second-factor"] = () => ({ ...LAST_USED, fresh_until: soon() });
    const { router } = mount("/settings/account?two-step=app");
    await screen.findByRole("dialog", { name: "Use a different authenticator app" });
    expect(screen.getByText(/After that, make new recovery codes/)).toBeInTheDocument();
    await givePassword();
    expect(await screen.findByLabelText("6-digit code from the app")).toBeInTheDocument();
    expect(bodies(BEGIN)).toEqual([{ current_password: "secret pw" }]);
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(router.state.location.search).toBe("");
    expect(screen.getByText(/use a different app first/)).toBeInTheDocument();
    expect(screen.getByText(/won’t ask for another one here until/)).toBeInTheDocument();
  });

  it("says who can help once a code is needed and none is left", async () => {
    answers["GET /api/v2/account/second-factor"] = () => LAST_USED;
    mount();
    expect(
      await screen.findByText("silo auth second-factor reset -user <name>"),
    ).toBeInTheDocument();
    expect(screen.getByText(/Ask an administrator of this server/)).toBeInTheDocument();
  });
});

// What the server answers for each kind of account: password_sign_in is whether
// a password signs it in now, can_set_up whether it has one the server can check.
describe.each([
  { kind: "a password account", password_sign_in: true, can_set_up: true },
  { kind: "a directory account", password_sign_in: true, can_set_up: true },
  {
    kind: "an administrator who may still use a password while they are off",
    password_sign_in: true,
    can_set_up: true,
  },
  {
    kind: "a password account while passwords are off",
    password_sign_in: false,
    can_set_up: true,
  },
  {
    kind: "an account that only uses a sign-in provider",
    password_sign_in: false,
    can_set_up: false,
  },
])("what it does for $kind", ({ password_sign_in, can_set_up }) => {
  const onlyChanges = /asks? for (a code|one) (only )?before changes like making an API key/;

  it("while it is on", async () => {
    answers["GET /api/v2/account/second-factor"] = () => ({ ...ON, password_sign_in, can_set_up });
    mount();
    expect(await screen.findByRole("button", { name: "Turn off" })).toBeVisible();
    expect(screen.queryAllByText(onlyChanges)).toHaveLength(password_sign_in ? 0 : 1);
    expect(screen.queryByText(/does nothing/)).toBeNull();
    // Both need a password the server can check.
    for (const name of ["Make new recovery codes", "Use a different app"]) {
      expect(screen.queryAllByRole("button", { name })).toHaveLength(can_set_up ? 1 : 0);
    }
  });

  if (!can_set_up) return;
  it("while it is off", async () => {
    answers["GET /api/v2/account/second-factor"] = () => ({ ...OFF, password_sign_in, can_set_up });
    mount();
    expect(await screen.findByRole("button", { name: "Set up two-step sign-in" })).toBeVisible();
    expect(screen.queryAllByText(onlyChanges)).toHaveLength(password_sign_in ? 0 : 1);
    expect(screen.queryAllByText(/Your password alone signs you in/)).toHaveLength(
      password_sign_in ? 1 : 0,
    );
    expect(screen.queryByText(/does nothing/)).toBeNull();
  });
});

it("asks for new codes after a lost answer also while the server takes no passwords", async () => {
  let turnedOn = false;
  answers["GET /api/v2/account/second-factor"] = () => ({
    ...(turnedOn ? ON : OFF),
    password_sign_in: false,
  });
  answers[CONFIRM] = () => {
    turnedOn = true;
    throw new Error("connection lost");
  };
  await reachScan();
  confirmCode();
  expect(await screen.findByText(/your recovery codes didn’t reach this page/)).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Make new recovery codes" })).toBeEnabled();
});

it("lets an account that no longer uses a password turn it off without one", async () => {
  answers["GET /api/v2/account/second-factor"] = () => ({
    ...ON,
    can_set_up: false,
    password_sign_in: false,
  });
  answers[REMOVE] = () => undefined;
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Turn off" }));
  const dialog = screen.getByRole("dialog");
  expect(within(dialog).queryByLabelText("Current password")).toBeNull();
  fireEvent.click(within(dialog).getByRole("button", { name: "Turn off" }));
  await waitFor(() => expect(toast.success).toHaveBeenCalledWith("Two-step sign-in is off"));
  expect(bodies(REMOVE)).toEqual([{}]);
});

describe("what the setup warns about", () => {
  const openSetUp = async () => {
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "Set up two-step sign-in" }));
    return screen.findByText(
      /hasn’t been updated yet, you may have to approve a new TV in a web browser/,
    );
  };

  it("promises the browser to older apps only where it works", async () => {
    await openSetUp();
    expect(
      screen.getByText(/^On a phone, tablet or computer, Silo apps .* sign in through the browser/),
    ).toBeInTheDocument();
    expect(screen.queryByText(/no public address/)).toBeNull();
  });

  it("without a public address it says to update the app or set an address, even where this page makes app codes", async () => {
    answers["GET /api/v2/auth/second-factor/capability"] = () => ({
      sign_in: true,
      enrollment: true,
      app_browser_sign_in: false,
    });
    answers["GET /api/v2/auth/keys/capability"] = () => ({ state: "available", app_codes: true });
    await openSetUp();
    expect(
      await screen.findByText(
        /^Silo apps that haven’t been updated yet won’t .* or ask an administrator of this server to set one/,
      ),
    ).toBeInTheDocument();
    expect(screen.queryByText(/Get a code for the Silo app/)).toBeNull();
    expect(screen.queryByText(/have to sign in through the browser/)).toBeNull();
  });

  it.each([
    ["an account that can't use its password", false],
    ["a break-glass account", true],
  ])("blames password sign-in being off, not the address, for %s", async (_, passwordSignIn) => {
    answers["GET /api/v2/auth/second-factor/capability"] = () => ({
      sign_in: true,
      enrollment: true,
      app_browser_sign_in: false,
    });
    answers["GET /api/v2/account/second-factor"] = () => ({
      ...OFF,
      password_sign_in: passwordSignIn,
    });
    answers["GET /api/v2/auth/providers"] = () => ({ items: [], password_login: false });
    await openSetUp();
    await waitFor(() => expect(screen.queryByText(/no public address/)).toBeNull());
    expect(screen.getByText(/because signing in with a password is turned off/)).toBeVisible();
  });
});
