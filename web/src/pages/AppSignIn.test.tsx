// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, screen, waitFor } from "@testing-library/react";

import opened from "../../../contracts/api/v2/fixtures/get_app_sign_in_ok.json";
import signedIn from "../../../contracts/api/v2/fixtures/sign_in_app_with_password_ok.json";
import codeNeeded from "../../../contracts/api/v2/fixtures/sign_in_app_with_password_second_factor_required.json";
import canceled from "../../../contracts/api/v2/fixtures/cancel_app_sign_in_ok.json";
import { v2Problem } from "@/api/v2/problems.test-support";
import { V2ProblemError, type Problem } from "@/api/v2/request";
import { renderRoutes } from "./authPage.test-support";
import AppSignIn from "./AppSignIn";

const request = vi.hoisted(() => vi.fn());
const leave = vi.hoisted(() => vi.fn());
const session = vi.hoisted(() => ({
  user: null as { username: string } | null,
  loading: false,
  isImpersonating: false,
}));

vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: request,
}));
vi.mock("@/lib/externalSignIn", async () => ({
  ...(await vi.importActual<typeof import("@/lib/externalSignIn")>("@/lib/externalSignIn")),
  leaveForProvider: leave,
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => session }));

const FLOW = "/api/v2/auth/app-sign-in/{flow}";
const needsCode = (challenge = true) =>
  new V2ProblemError("test", {
    ...codeNeeded,
    second_factor: challenge ? codeNeeded.second_factor : { methods: ["totp"] },
  } as Problem);

/** Answers each operation in turn: a value resolves, an error rejects. */
function answers(steps: Record<string, unknown[]>) {
  request.mockImplementation((key: string) => {
    if (key === `GET ${FLOW}` && !steps[key]) return Promise.resolve(opened);
    const next = steps[key]?.shift();
    if (next === undefined) throw new Error(`unexpected ${key}`);
    return next instanceof Error ? Promise.reject(next) : Promise.resolve(next);
  });
}

const sent = (step: string) =>
  request.mock.calls
    .filter(([key]) => key === `POST ${FLOW}/${step}`)
    .map(([, options]) => (options as { body: unknown }).body);

const mount = () => renderRoutes("/login/app?flow=f1", { "/login/app": <AppSignIn /> });
const press = (name: string | RegExp) => fireEvent.click(screen.getByRole("button", { name }));

async function enterPassword() {
  fireEvent.change(await screen.findByLabelText("Username"), { target: { value: "alice" } });
  fireEvent.change(screen.getByLabelText("Password"), { target: { value: "pw" } });
  press("Sign in");
}

async function enterCode() {
  fireEvent.change(await screen.findByLabelText(/code/i), { target: { value: "123 456" } });
  press("Continue");
}

beforeEach(() => {
  Object.assign(session, { user: null, loading: false, isImpersonating: false });
});
afterEach(() => {
  cleanup();
  request.mockReset();
  leave.mockReset();
});

it("sends the browser back to the app after the password and the code", async () => {
  answers({
    [`POST ${FLOW}/password`]: [needsCode()],
    [`POST ${FLOW}/second-factor`]: [signedIn],
  });
  mount();
  expect(await screen.findByText(`Sign in to ${opened.server_name}`)).toBeTruthy();
  await enterPassword();
  await enterCode();
  await waitFor(() => expect(leave).toHaveBeenCalledExactlyOnceWith(signedIn.redirect_url));
  expect(sent("second-factor")).toEqual([
    { challenge: codeNeeded.second_factor.challenge, method: "totp", code: "123456" },
  ]);
  // A browser that opens apps only from a tap needs the link.
  expect(screen.getByRole("link", { name: "Open the app" }).getAttribute("href")).toBe(
    signedIn.redirect_url,
  );
});

it("never signs the app in to the browser's account without being asked", async () => {
  session.user = { username: "alice" };
  answers({ [`POST ${FLOW}/continue`]: [needsCode(false), signedIn] });
  mount();
  await screen.findByRole("button", { name: "Continue as alice" });
  expect(request).toHaveBeenCalledTimes(1);
  press("Continue as alice");
  await enterCode();
  await waitFor(() => expect(leave).toHaveBeenCalledExactlyOnceWith(signedIn.redirect_url));
  expect(sent("continue")).toEqual([{}, { second_factor: { method: "totp", code: "123456" } }]);
});

it.each([
  ["the app asks for another account", { ...opened, choose_account: true }, false],
  ["an administrator is viewing as the account", opened, true],
])("asks for a password when %s", async (_, page, impersonating) => {
  Object.assign(session, { user: { username: "alice" }, isImpersonating: impersonating });
  answers({ [`GET ${FLOW}`]: [page] });
  mount();
  expect(await screen.findByLabelText("Username")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Continue as alice" })).toBeNull();
});

it("falls back to the password when the browser's session cannot be used", async () => {
  session.user = { username: "alice" };
  answers({
    [`POST ${FLOW}/continue`]: [v2Problem(403, "permission_denied", "permission_denied")],
  });
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Continue as alice" }));
  expect((await screen.findByRole("alert")).textContent).toContain("Enter your username");
  expect(screen.getByLabelText("Password")).toBeTruthy();
});

it("keeps the code step after a wrong code and starts again once the challenge is over", async () => {
  answers({
    [`POST ${FLOW}/password`]: [needsCode()],
    [`POST ${FLOW}/second-factor`]: [
      v2Problem(422, "validation_failed", "validation_failed"),
      v2Problem(401, "challenge_invalid", "challenge_invalid"),
    ],
  });
  mount();
  await enterPassword();
  await enterCode();
  await screen.findByRole("alert");
  await enterCode();
  expect((await screen.findByLabelText("Password")) as HTMLInputElement).toHaveProperty(
    "value",
    "",
  );
  expect(screen.getByRole("alert").textContent).toContain("Enter your password again");
  expect(leave).not.toHaveBeenCalled();
});

it.each([
  ["accepted", signedIn],
  ["refused", v2Problem(404, "not_found", "not_found")],
])("ignores a code that is %s after the person went back", async (_, late) => {
  let settle!: () => void;
  answers({ [`POST ${FLOW}/password`]: [needsCode()] });
  const answered = request.getMockImplementation()!;
  request.mockImplementation((key: string) =>
    key === `POST ${FLOW}/second-factor`
      ? new Promise((resolve, reject) => {
          settle = () => (late instanceof Error ? reject(late) : resolve(late));
        })
      : answered(key),
  );
  mount();
  await enterPassword();
  await enterCode();
  await waitFor(() => expect(sent("second-factor")).toHaveLength(1));
  press("Back to sign-in");
  await act(async () => settle());
  expect(leave).not.toHaveBeenCalled();
  expect(screen.getByLabelText("Password")).toBeTruthy();
});

it("tells someone who lost their phone where to set up a new app", async () => {
  answers({ [`POST ${FLOW}/password`]: [needsCode()] });
  mount();
  await enterPassword();
  fireEvent.click(await screen.findByRole("button", { name: "Use a recovery code instead" }));
  expect(screen.getByText(/Sign in on this server’s website/)).toBeTruthy();
});

it("says who can help when the account's app and recovery codes are gone", async () => {
  answers({
    [`POST ${FLOW}/password`]: [v2Problem(403, "second_factor_unavailable", "gone")],
  });
  mount();
  await enterPassword();
  expect((await screen.findByRole("alert")).textContent).toContain("Ask an administrator");
});

it("says a disabled account is disabled, and lets the person try another", async () => {
  answers({
    [`POST ${FLOW}/password`]: [v2Problem(403, "permission_denied", "permission_denied")],
  });
  mount();
  await enterPassword();
  expect((await screen.findByRole("alert")).textContent).toBe("This account is disabled.");
  expect(screen.getByLabelText("Username")).toBeTruthy();
});

it("ends with a message at whatever step the sign-in is over", async () => {
  answers({ [`GET ${FLOW}`]: [v2Problem(404, "not_found", "not_found")] });
  mount();
  expect(await screen.findByText("Start again in the app")).toBeTruthy();
  cleanup();
  answers({
    [`POST ${FLOW}/password`]: [needsCode()],
    [`POST ${FLOW}/second-factor`]: [v2Problem(404, "not_found", "not_found")],
  });
  mount();
  await enterPassword();
  await enterCode();
  expect(await screen.findByText("Start again in the app")).toBeTruthy();
});

it("cancels back to the app", async () => {
  answers({ [`POST ${FLOW}/cancel`]: [canceled] });
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Cancel and return to the app" }));
  await waitFor(() => expect(leave).toHaveBeenCalledExactlyOnceWith(canceled.redirect_url));
  expect(screen.getByRole("status").textContent).toContain("The app was not signed in.");
});

it("offers another try when the server cannot be reached", async () => {
  answers({ [`GET ${FLOW}`]: [new TypeError("Failed to fetch"), opened] });
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Try again" }));
  expect(await screen.findByLabelText("Username")).toBeTruthy();
});
