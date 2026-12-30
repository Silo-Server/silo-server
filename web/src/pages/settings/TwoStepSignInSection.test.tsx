// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { v2 } from "@/api/v2/request";
import { refusal, refusedMember } from "@/test/secondFactorProblem";
import { TwoStepSignInSection } from "./TwoStepSignInSection";

const viewer = vi.hoisted(() => ({ isImpersonating: false, isPrimary: true }));
const toast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({
    user: { id: 1, username: "laura" },
    isImpersonating: viewer.isImpersonating,
    providers: [
      { id: "local", mode: "credentials" },
      { id: "plugin:6:ldap", installation_id: "6", mode: "credentials" },
    ],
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
const OFF = { enrolled: false, recovery_codes_remaining: 0 };
const ON = {
  enrolled: true,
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
    "GET /api/v2/auth/second-factor/capability": () => ({ sign_in: true, enrollment: true }),
    "GET /api/v2/account/second-factor": () => OFF,
    "GET /api/v2/account/password/capability": () => ({ allowed: true }),
    "GET /api/v2/account/identities": () => ({ items: [] }),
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

function mount() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <TwoStepSignInSection />
    </QueryClientProvider>,
  );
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
    ["explains that an account without a password has no second step", [], false],
    ["offers it to an account that signs in with a directory password", ["6"], true],
  ])("%s", async (_, installations, offered) => {
    answers["GET /api/v2/account/password/capability"] = () => ({ allowed: false });
    answers["GET /api/v2/account/identities"] = () => ({
      items: installations.map((id) => ({ id: "1", installation_id: id })),
    });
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

  it("doesn't go on without knowing the API keys", async () => {
    answers["GET /api/v2/api-keys"] = refuse(new Error("down"));
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "Set up two-step sign-in" }));
    expect(await screen.findByText(/couldn’t load your API keys/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Continue" })).toBeDisabled();
  });

  it.each([
    ["a wrong password", refusedMember("body.current_password"), "That isn’t your password."],
    ["too many tries", refusal(429, "rate_limited", {}, 60), "Try again in 1 minute."],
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
