// @vitest-environment jsdom
import { cleanup, fireEvent, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setRefreshToken } from "@/api/client";
import { bodiesSentTo, json, openLink, renderRoutes } from "./authPage.test-support";
import PasswordReset from "./PasswordReset";
import completed from "../../../contracts/api/v2/fixtures/password_reset_completed.json";
import lookupFixture from "../../../contracts/api/v2/fixtures/password_reset_lookup.json";
import capabilityFixture from "../../../contracts/api/v2/fixtures/password_reset_capability.json";
import policyFixture from "../../../contracts/api/v2/fixtures/get_password_policy_ok.json";

const auth = vi.hoisted(() => ({
  completeLogin: vi.fn(),
}));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ ...auth, user: null, logout: vi.fn(), selectProfile: vi.fn(), loading: false }),
  getBootstrapProfile: () => null,
}));
vi.mock("@/hooks/queries/profiles", () => ({
  listProfiles: async () => ({ profiles: [] }),
}));
vi.mock("@/components/auth/AuthBackground", () => ({ AuthBackground: () => null }));
let submit: () => Promise<Response>;
const fetchMock = vi.fn<typeof fetch>();

function mount(link = "/reset-password#secret-token") {
  openLink(link);
  return renderRoutes("/reset-password", {
    "/reset-password": <PasswordReset />,
    "/profiles": <p>Profile picker</p>,
    "/login": <p>Ordinary login</p>,
    "/forgot-password": <p>Request a link</p>,
  });
}
async function fill(password = "new-password", confirmation = password) {
  fireEvent.change(await screen.findByLabelText("New password"), { target: { value: password } });
  fireEvent.change(screen.getByLabelText("Confirm new password"), {
    target: { value: confirmation },
  });
}
function send() {
  fireEvent.submit(screen.getByRole("button", { name: "Save password" }).closest("form")!);
}
const completions = () => bodiesSentTo(fetchMock, "/api/v2/password-resets/complete");
const lookups = () => bodiesSentTo(fetchMock, "/api/v2/password-resets/lookup");

beforeEach(() => {
  setAccessToken(null);
  setRefreshToken(null);
  submit = async () => json(completed);
  fetchMock.mockImplementation(async (url, options) => {
    if (String(url).includes("/capabilities/password-reset")) {
      return json({ ...capabilityFixture, state: "disabled" });
    }
    if (String(url).includes("/auth/password-policy")) return json(policyFixture);
    return options?.method === "POST" && !String(url).endsWith("/lookup")
      ? submit()
      : json(lookupFixture);
  });
  vi.stubGlobal("fetch", fetchMock);
});
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
  vi.unstubAllGlobals();
});

it("sets the password through the link, signs in, and continues to the profiles", async () => {
  mount();
  await screen.findByText(new RegExp(`For ${lookupFixture.username}`));
  await fill();
  send();
  await screen.findByText("Profile picker");
  expect(auth.completeLogin).toHaveBeenCalledWith(
    expect.objectContaining({ access_token: completed.tokens.access_token }),
  );
  expect(lookups()).toEqual([{ token: "secret-token" }]);
  expect(completions()).toEqual([{ token: "secret-token", password: "new-password" }]);
  // The token travels only in request bodies: no URL the page asked for, and
  // not the address its requests name as their Referer, carries it.
  expect(fetchMock.mock.calls.some(([url]) => String(url).includes("secret-token"))).toBe(false);
  expect(window.location.href).not.toContain("secret-token");
});

it("reports a committed reset whose sign-in failed without replaying it", async () => {
  submit = async () =>
    json({
      status: "completed",
      login_status: "sign_in_required",
      username: lookupFixture.username,
    });
  mount();
  await fill();
  send();
  await screen.findByText(new RegExp(`Sign in as ${lookupFixture.username}`));
  expect(auth.completeLogin).not.toHaveBeenCalled();
  expect(completions()).toHaveLength(1);
});
