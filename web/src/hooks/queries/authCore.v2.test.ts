// TODO: this file redefines window.location, which is not configurable in VM
// contexts, so it runs on the threads pool (THREADS_TESTS in vite.config.ts).
// Make it VM-safe and drop it from that list.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import refreshSessionOk from "../../../../contracts/api/v2/fixtures/refresh_session_ok.json";
import refreshSessionRevoked from "../../../../contracts/api/v2/fixtures/refresh_session_revoked.json";

import { setAccessToken, setRefreshToken, setProfileId, setProfileToken } from "@/api/client";
import { v2 } from "@/api/v2/request";
import { navigateToPluginRoute } from "@/lib/buildPluginHref";
import { pluginRouteHref } from "@/lib/pluginRouteHref";

vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ profile: { id: "p-owner" } }),
}));

const JSON_HEADERS = { "Content-Type": "application/json" };

function json(body: unknown, status = 200, headers: Record<string, string> = JSON_HEADERS) {
  return new Response(JSON.stringify(body), { status, headers });
}

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("tok-user");
  setRefreshToken("ref");
  setProfileId("p-owner");
  setProfileToken(null);
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("credential responses", () => {
  it.each([
    [
      "login",
      () => v2("POST /api/v2/auth/login", { body: { username: "laura", password: "wrong" } }),
    ],
    ["refresh", () => v2("POST /api/v2/auth/refresh", { body: { refresh_token: "expired" } })],
    [
      "device poll",
      () => v2("POST /api/v2/auth/device/poll", { body: { device_code: "expired" } }),
    ],
  ] as const)(
    "does not refresh an existing session or replay rejected %s",
    async (_name, exchange) => {
      const refusal = () =>
        json(refreshSessionRevoked, 401, { "Content-Type": "application/problem+json" });
      const fetchMock = vi
        .fn<typeof fetch>()
        .mockResolvedValueOnce(refusal())
        .mockResolvedValueOnce(json(refreshSessionOk))
        .mockResolvedValueOnce(refusal());
      vi.stubGlobal("fetch", fetchMock);

      await expect(exchange()).rejects.toMatchObject({ status: 401 });
      expect(fetchMock).toHaveBeenCalledTimes(1);
      expect(localStorage.getItem("refresh_token")).toBe("ref");
    },
  );
});

describe("plugin launch", () => {
  it("waits for the cookie and discards navigation after a profile switch", async () => {
    let complete!: (value: Response) => void;
    const pending = new Promise<Response>((resolve) => {
      complete = resolve;
    });
    const fetchMock = vi.fn<typeof fetch>(() => pending);
    vi.stubGlobal("fetch", fetchMock);
    const location = { href: "/admin/plugins" };
    vi.stubGlobal("location", location);
    const launch = navigateToPluginRoute(pluginRouteHref(3, "/"));
    expect(location.href).toBe("/admin/plugins");
    setProfileId("another-profile");
    complete(json({ expires_in: 300 }));
    await launch;
    expect(location.href).toBe("/admin/plugins");
  });
});
