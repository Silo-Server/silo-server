// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, screen, waitFor } from "@testing-library/react";
import { useLocation } from "react-router";

import completionOk from "../../../contracts/api/v2/fixtures/complete_oauth_login_ok.json";
import { getAccessToken, setAccessToken } from "@/api/client";
import { v2Problem } from "@/api/v2/problems.test-support";
import { renderRoutes } from "./authPage.test-support";
import { storage } from "@/utils/storage";
import OAuthComplete from "./OAuthComplete";

const request = vi.hoisted(() => vi.fn());
const completeLogin = vi.hoisted(() => vi.fn());

vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: request,
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ completeLogin }) }));

const COMPLETION = { ...completionOk, next: "/activate?code=48217730" };

function Where() {
  const location = useLocation();
  return <p data-testid="where">{location.pathname + location.search}</p>;
}

function mount() {
  renderRoutes("/login/oauth-complete", {
    "/login/oauth-complete": <OAuthComplete />,
    "*": <Where />,
  });
}

async function landedOn(path: string) {
  await waitFor(() => expect(screen.getByTestId("where").textContent).toBe(path));
}

beforeEach(() => {
  window.history.replaceState(null, "", "/login/oauth-complete?code=one-time");
});
afterEach(() => {
  cleanup();
  request.mockReset();
  completeLogin.mockReset();
  localStorage.clear();
  setAccessToken(null);
  window.history.replaceState(null, "", "/");
});

it("redeems the code once and goes on to where the sign-in started", async () => {
  request.mockResolvedValue(COMPLETION);
  mount();
  await landedOn("/activate?code=48217730");
  // One request: the answer carries the account, so nothing is half signed in
  // while another tab can change the browser's session.
  expect(request.mock.calls).toEqual([
    ["POST /api/v2/auth/oauth/complete", { body: { code: "one-time" } }],
  ]);
  // The single-use code leaves the address bar.
  expect(window.location.search).toBe("");
  expect(completeLogin).toHaveBeenCalledWith(
    expect.objectContaining({
      access_token: "acc",
      refresh_token: "ref",
      user: expect.objectContaining({ id: 1, username: "laura" }),
    }),
  );
});

it("sends a refused code back to the login page, leaving another tab's sign-in alone", async () => {
  request.mockImplementation(async () => {
    // Another tab signs in while the code is redeemed, and this one follows it.
    storage.set(storage.KEYS.REFRESH_TOKEN, "refresh-other-tab");
    setAccessToken("access-other-tab");
    throw v2Problem(400, "invalid_grant", "raw");
  });
  mount();
  await landedOn("/login?error=oauth_failed&reason=session_expired");
  expect(completeLogin).not.toHaveBeenCalled();
  expect(getAccessToken()).toBe("access-other-tab");
  expect(storage.get(storage.KEYS.REFRESH_TOKEN)).toBe("refresh-other-tab");
});
