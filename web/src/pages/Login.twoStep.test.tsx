// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, configure, fireEvent, screen, waitFor } from "@testing-library/react";
import completedLogin from "../../../contracts/api/v2/fixtures/complete_login_second_factor_ok.json";
import { refusal, refusedMember } from "@/test/secondFactorProblem";
import { renderLogin, signInWithPassword } from "./loginPage.test-support";

const toast = vi.hoisted(() => ({ error: vi.fn(), success: vi.fn() }));
vi.mock("sonner", () => ({ toast }));
const request = vi.hoisted(() => vi.fn());
const navigateAfterLogin = vi.hoisted(() => vi.fn(async () => undefined));
const redirects = vi.hoisted(() => [] as unknown[]);
const wentTo = vi.hoisted(() => [] as unknown[]);
const auth = vi.hoisted(() => ({ login: vi.fn(), completeLogin: vi.fn() }));
vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: request,
}));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ loading: false, setupLoading: false, user: null, providers: [], ...auth }),
  getBootstrapProfile: vi.fn(),
}));
vi.mock("@/hooks/usePostSignInNavigation", () => ({
  CHANGE_PASSWORD_PATH: "/change-password",
  usePostSignInNavigation: (redirect: unknown) => {
    redirects.push(redirect);
    return () => {
      wentTo.push(redirect);
      return navigateAfterLogin();
    };
  },
}));
vi.mock("@/hooks/useServerBranding", () => ({
  useServerBranding: () => ({ serverName: "Silo", loginSubtitle: "Sign in" }),
}));
vi.mock("@/components/auth/AuthBackground", () => ({ AuthBackground: () => null }));

const EXCHANGE = "POST /api/v2/auth/login/second-factor";
let capability: () => Promise<unknown>;
let exchange: () => Promise<unknown>;
const exchanges = () => request.mock.calls.filter(([operation]) => operation === EXCHANGE);
const codeNeeded = () =>
  refusal(403, "second_factor_required", {
    second_factor: { challenge: "ch-1", methods: ["totp", "recovery_code"] },
  });

beforeEach(() => {
  capability = async () => ({ sign_in: true, enrollment: true });
  exchange = async () => completedLogin;
  redirects.length = 0;
  wentTo.length = 0;
  request.mockImplementation((operation: string) => {
    if (operation === "GET /api/v2/auth/second-factor/capability") return capability();
    if (operation === EXCHANGE) return exchange();
    return Promise.resolve({ enabled: false });
  });
  auth.login.mockRejectedValue(codeNeeded());
});
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

async function reachCodeStep(entry?: string) {
  const view = renderLogin(entry);
  signInWithPassword("laura");
  await screen.findByLabelText("6-digit code");
  return view;
}
function sendCode(code = "123456") {
  fireEvent.change(screen.getByLabelText("6-digit code"), { target: { value: code } });
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
}

it.each([
  ["the server can ask for a code", async () => ({ sign_in: true }), true],
  ["the server has it switched off", async () => ({ sign_in: false }), false],
  ["an older server doesn't know it", () => Promise.reject(refusal(404, "not_found")), false],
])("tells the server this page can ask for a code only when %s", async (_, answer, sent) => {
  capability = answer;
  renderLogin();
  signInWithPassword("laura");
  await waitFor(() =>
    expect(auth.login).toHaveBeenCalledWith("laura", "pw", undefined, { secondFactor: sent }),
  );
});

// A page that doesn't say it can ask for a code is refused as if passwords were
// off, so an unanswered capability must neither hold the sign-in nor be believed.
describe("when the server is slow to say whether it can ask for a code", () => {
  const stalled = () => new Promise(() => undefined);
  const failing = () => Promise.reject(new Error("bad gateway"));
  const answering = async () => ({ sign_in: true, enrollment: true });
  const passwordsOff = () => refusal(403, "local_login_disabled");
  const wait = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));
  const sentStep = () => auth.login.mock.calls.map(([, , , options]) => options.secondFactor);

  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  async function submitWhile(answer: () => Promise<unknown>) {
    capability = answer;
    const page = renderLogin();
    await wait(0);
    signInWithPassword("laura");
    return page;
  }

  it("uses an answer that arrives within a second", async () => {
    await submitWhile(
      () => new Promise((resolve) => setTimeout(() => resolve({ sign_in: true }), 900)),
    );
    await wait(890);
    expect(auth.login).not.toHaveBeenCalled();
    await wait(20);
    expect(sentStep()).toEqual([true]);
  });

  it.each([
    ["stalls", stalled],
    ["fails", failing],
  ])("signs in after a second when the read %s", async (_, answer) => {
    auth.login.mockResolvedValue({ id: 1 });
    await submitWhile(answer);
    await wait(1_000);
    expect(sentStep()).toEqual([false]);
    expect(navigateAfterLogin).toHaveBeenCalledTimes(1);
  });

  it.each([
    ["stalled", stalled],
    ["failed", failing],
  ])("reads again and repeats the sign-in once after a read that %s", async (_, answer) => {
    auth.login.mockImplementationOnce(() => {
      capability = answering;
      return Promise.reject(passwordsOff());
    });
    await submitWhile(answer);
    await wait(1_000);
    expect(sentStep()).toEqual([false, true]);
    expect(screen.getByLabelText("6-digit code")).toBeInTheDocument();
  });

  it.each([
    ["stalling", stalled],
    ["failing", failing],
  ])("blames the connection, not the server's settings, while it keeps %s", async (_, answer) => {
    auth.login.mockRejectedValue(passwordsOff());
    await submitWhile(answer);
    await wait(6_000);
    expect(sentStep()).toEqual([false]);
    expect(toast.error).toHaveBeenCalledWith(
      "Silo couldn’t sign you in. Check your connection and try again.",
    );
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.getByRole("button", { name: "Sign in" })).toBeEnabled();
  });

  it.each([
    ["a server that can't ask for one", async () => ({ sign_in: false })],
    ["an older server", () => Promise.reject(refusal(404, "not_found"))],
  ])("believes the refusal of %s once it is known", async (_, answer) => {
    auth.login.mockRejectedValue(passwordsOff());
    await submitWhile(stalled);
    capability = answer;
    await wait(1_000);
    expect(sentStep()).toEqual([false]);
    expect(screen.getByRole("alert")).toHaveTextContent("Password sign-in is turned off");
  });

  it("sends no password once the person has left during the first wait", async () => {
    const page = await submitWhile(stalled);
    await wait(500);
    page.unmount();
    await wait(6_000);
    expect(auth.login).not.toHaveBeenCalled();
    expect(navigateAfterLogin).not.toHaveBeenCalled();
    expect(toast.error).not.toHaveBeenCalled();
  });

  it.each([
    ["answers", () => new Promise((resolve) => setTimeout(() => resolve({ sign_in: true }), 500))],
    ["stalls", stalled],
  ])("doesn't repeat the sign-in once the person has left and the reread %s", async (_, reread) => {
    auth.login.mockImplementationOnce(() => {
      capability = reread;
      return Promise.reject(passwordsOff());
    });
    auth.login.mockResolvedValue({ id: 1 });
    const page = await submitWhile(stalled);
    await wait(1_100);
    expect(sentStep()).toEqual([false]);
    page.unmount();
    await wait(6_000);
    expect(sentStep()).toEqual([false]);
    expect(navigateAfterLogin).not.toHaveBeenCalled();
    expect(toast.error).not.toHaveBeenCalled();
  });

  it("finishes a sign-in already sent when the person leaves", async () => {
    let accept!: (user: unknown) => void;
    auth.login.mockImplementation(() => new Promise((resolve) => (accept = resolve)));
    const page = await submitWhile(stalled);
    await wait(1_000);
    page.unmount();
    accept({ id: 1 });
    await wait(0);
    expect(navigateAfterLogin).toHaveBeenCalledTimes(1);
  });

  it("signs in under StrictMode, which mounts the page twice", async () => {
    configure({ reactStrictMode: true });
    try {
      auth.login.mockResolvedValue({ id: 1 });
      await submitWhile(stalled);
      await wait(1_000);
      expect(sentStep()).toEqual([false]);
      expect(navigateAfterLogin).toHaveBeenCalledTimes(1);
    } finally {
      configure({ reactStrictMode: false });
    }
  });

  it("believes it at once where the page did say so", async () => {
    auth.login.mockRejectedValue(passwordsOff());
    await submitWhile(answering);
    await wait(0);
    expect(sentStep()).toEqual([true]);
    expect(screen.getByRole("alert")).toHaveTextContent("Password sign-in is turned off");
  });
});

it("signs in with a code and keeps the page the sign-in was asked for", async () => {
  await reachCodeStep("/login?redirect=%2Factivate%3Fcode%3DABCD");
  sendCode();
  await waitFor(() => expect(navigateAfterLogin).toHaveBeenCalledTimes(1));
  expect(exchanges()[0]?.[1]).toMatchObject({
    body: { challenge: "ch-1", method: "totp", code: "123456" },
  });
  expect(auth.completeLogin).toHaveBeenCalledTimes(1);
  expect(redirects.at(-1)).toBe("/activate?code=ABCD");
});

it.each([
  ["Set up an app now", "/settings/account?two-step=app"],
  ["Not now", "/activate"],
])("offers a new app after a recovery code: %s", async (choice, target) => {
  await reachCodeStep("/login?redirect=%2Factivate");
  fireEvent.click(screen.getByRole("button", { name: "Use a recovery code instead" }));
  fireEvent.change(screen.getByLabelText("Recovery code"), { target: { value: "AAAA-BBBB" } });
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  fireEvent.click(await screen.findByRole("button", { name: choice }));
  // Signed in before the choice, so a reload loses nothing.
  expect(auth.completeLogin).toHaveBeenCalledTimes(1);
  expect(wentTo).toEqual([target]);
});

it("says who can help when the account's app and recovery codes are gone", async () => {
  auth.login.mockRejectedValue(refusal(403, "second_factor_unavailable"));
  renderLogin();
  signInWithPassword("laura");
  expect(await screen.findByRole("alert")).toHaveTextContent(
    /Ask an administrator of this server.*silo auth second-factor reset -user <name>/,
  );
});

it("stays at the code for a wrong one", async () => {
  exchange = () => Promise.reject(refusedMember("body.code"));
  await reachCodeStep();
  sendCode();
  expect(await screen.findByRole("alert")).toHaveTextContent("That code didn’t work.");
  expect(auth.completeLogin).not.toHaveBeenCalled();
});

it("goes back to the password, and says why, when the step has ended", async () => {
  exchange = () => Promise.reject(refusal(401, "challenge_invalid"));
  await reachCodeStep();
  sendCode();
  expect(await screen.findByLabelText("Password")).toHaveValue("");
  expect(screen.getByLabelText("Username")).toHaveValue("laura");
  expect(screen.getByRole("alert")).toHaveTextContent("Enter your password again.");
});

it("ignores a code accepted after the person went back", async () => {
  let accept!: (value: unknown) => void;
  exchange = () => new Promise((resolve) => (accept = resolve));
  await reachCodeStep();
  sendCode();
  await waitFor(() => expect(exchanges()).toHaveLength(1));
  fireEvent.click(screen.getByRole("button", { name: "Back to sign-in" }));
  expect(exchanges()[0]?.[1].signal.aborted).toBe(true);
  accept(completedLogin);
  await screen.findByLabelText("Password");
  await Promise.resolve();
  expect(auth.completeLogin).not.toHaveBeenCalled();
  expect(navigateAfterLogin).not.toHaveBeenCalled();
});
