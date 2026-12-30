// @vitest-environment jsdom
import { act, cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { useLocation } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { v2 } from "@/api/v2/request";
import { refusal } from "@/test/secondFactorProblem";
import ActivateDevice from "./ActivateDevice";
import { renderRoutes } from "./authPage.test-support";

const auth = vi.hoisted(() => ({
  user: null as null | { username: string },
  profile: null as null | { id: string },
  isImpersonating: false,
  logout: vi.fn(),
  logoutOfSiloOnly: vi.fn(),
}));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ ...auth, loading: false, setupLoading: false }),
}));
vi.mock("@/hooks/useBranding", () => ({
  useBranding: () => ({ serverName: "Branded" }),
}));
vi.mock("@/components/auth/AuthBackground", () => ({ AuthBackground: () => null }));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
const profiles = vi.hoisted(() => ({
  list: [] as Array<{ id: string; name: string; has_pin: boolean }>,
  verify: vi.fn(),
}));
vi.mock("@/hooks/queries/profiles", () => ({
  useProfiles: () => ({ data: profiles.list, isLoading: false, isError: false, refetch: vi.fn() }),
  verifyProfilePIN: (...args: unknown[]) => profiles.verify(...args),
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => null,
  captureProfileRequestContextAs: (profileId: string, profileToken: string | null) => ({
    accessToken: "acc",
    authContextVersion: 1,
    serverOrigin: "",
    profileId,
    profileToken,
  }),
}));

const pending = {
  status: "pending",
  user_code: "4821-7730",
  match_code: "warm pony",
  device_name: "Living room TV",
  device_platform: "tvos",
  ip_address_hint: "192.168.*.*",
  expires_at: "2026-01-02T03:14:05.678Z",
  requested_at: new Date(Date.now() - 10_000).toISOString(),
  client_purpose: "device_login",
  temporary: false,
  server_name: "Media Room",
};

let lookups: Array<Record<string, unknown>>;
const decisions: Array<{ op: string; body: unknown }> = [];

function Where() {
  const location = useLocation();
  return <p data-testid="where">{location.pathname + location.search}</p>;
}

function mount(entry: string) {
  return renderRoutes(entry, {
    "/activate": (
      <>
        <ActivateDevice />
        <Where />
      </>
    ),
    "/login": <Where />,
  });
}

beforeEach(() => {
  auth.user = { username: "laura" };
  auth.profile = null;
  profiles.list = [];
  profiles.verify.mockReset();
  auth.isImpersonating = false;
  auth.logout.mockReset();
  auth.logoutOfSiloOnly.mockReset();
  decisions.length = 0;
  lookups = [pending];
  vi.mocked(v2).mockImplementation(((op: string, options?: { body?: unknown }) => {
    if (op === "GET /api/v2/auth/device") {
      const next = lookups.length > 1 ? lookups.shift() : lookups[0];
      if (next instanceof Error) return Promise.reject(next);
      return Promise.resolve(next);
    }
    decisions.push({ op, body: options?.body });
    return Promise.resolve({ status: op.endsWith("/approve") ? "approved" : "denied" });
  }) as never);
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

it.each(["success", "failure"])(
  "keeps a new code pending when the previous approval returns %s",
  async (outcome) => {
    let finishApproval = () => {};
    const approval = new Promise((resolve, reject) => {
      finishApproval = () =>
        outcome === "success"
          ? resolve({ status: "approved" })
          : reject(new Error("approval failed"));
    });
    let firstLookup = true;
    const second = { ...pending, user_code: "9153-6204", device_name: "Bedroom TV" };
    vi.mocked(v2).mockImplementation(((
      op: string,
      options?: { body?: unknown; query?: { code?: string } },
    ) => {
      if (op === "GET /api/v2/auth/device") {
        if (options?.query?.code === "91536204") return Promise.resolve(second);
        if (firstLookup) {
          firstLookup = false;
          return Promise.resolve(pending);
        }
        return Promise.reject(new Error("reload failed"));
      }
      decisions.push({ op, body: options?.body });
      return approval;
    }) as never);

    mount("/activate?code=48217730");
    await screen.findByText("Allow Living room TV to sign in?");
    fireEvent.click(screen.getByRole("button", { name: "Approve sign-in" }));
    fireEvent.click(screen.getByRole("button", { name: "Enter another code" }));
    const input = await screen.findByLabelText("Enter the code shown on your device");
    fireEvent.change(input, { target: { value: "91536204" } });
    fireEvent.click(screen.getByRole("button", { name: "Continue" }));
    await screen.findByText("Allow Bedroom TV to sign in?");

    await act(async () => finishApproval());
    expect(screen.getByText("9153 6204")).toBeTruthy();
    expect(screen.getByText("Allow Bedroom TV to sign in?")).toBeTruthy();
    expect(screen.queryByText("Done. Living room TV is signing in.")).toBeNull();
    expect(screen.queryByText("Couldn't approve sign-in. Try again.")).toBeNull();
    expect(screen.getByRole("button", { name: "Approve sign-in" }).hasAttribute("disabled")).toBe(
      false,
    );
    expect(decisions).toEqual([
      { op: "POST /api/v2/auth/device/approve", body: { code: "48217730" } },
    ]);
  },
);

it("asks a signed-out approver to sign in and keeps the code", async () => {
  auth.user = null;
  lookups = [{ ...pending, server_id: "3f2a9d5e-6b1c" }];
  mount("/activate?code=48217730");
  const link = await screen.findByRole("link", { name: "Sign in to approve" });
  expect(screen.queryByRole("link", { name: "Open in the Silo app" })).toBeNull();
  expect(link.getAttribute("href")).toBe("/login?redirect=%2Factivate%3Fcode%3D48217730");
  expect(screen.queryByRole("button", { name: "Approve sign-in" })).toBeNull();
});

it("switches account without losing the code or ending the provider's session", async () => {
  mount("/activate?code=48217730");
  fireEvent.click(await screen.findByRole("button", { name: "Not you? Switch account" }));
  // Silo sign-out only: the provider's own logout would sign the person out
  // of everything else that uses it.
  expect(auth.logoutOfSiloOnly).toHaveBeenCalled();
  expect(auth.logout).not.toHaveBeenCalled();
  await waitFor(() =>
    expect(screen.getByTestId("where").textContent).toBe(
      "/login?redirect=%2Factivate%3Fcode%3D48217730&switch_account=1",
    ),
  );
});

const quickConnect = {
  ...pending,
  user_code: "482177",
  device_name: "Firefox",
  device_platform: "Jellyfin Web",
  client_purpose: "jellyfin_quick_connect",
};

function recordQuickConnectDecisions() {
  const calls: Array<{ op: string; body: unknown; profileContext?: unknown }> = [];
  let lookupCount = 0;
  vi.mocked(v2).mockImplementation(((
    op: string,
    options?: { body?: unknown; profileContext?: unknown },
  ) => {
    if (op === "GET /api/v2/auth/device") {
      lookupCount++;
      return Promise.resolve(quickConnect);
    }
    calls.push({ op, body: options?.body, profileContext: options?.profileContext });
    return Promise.resolve({ status: "approved" });
  }) as never);
  return { calls, lookups: () => lookupCount };
}

it("approves a Quick Connect request for the chosen profile with its PIN", async () => {
  profiles.list = [
    { id: "p-laura", name: "Laura", has_pin: false },
    { id: "p-kids", name: "Kids", has_pin: true },
  ];
  auth.profile = { id: "p-laura" };
  profiles.verify.mockResolvedValue({ valid: true, profile_token: "kids-token" });
  const recorded = recordQuickConnectDecisions();
  mount("/activate?code=482177");
  await screen.findByText("Allow Firefox to sign in?");
  expect(screen.getByText("Make sure this code matches")).toBeTruthy();
  expect(screen.getByText("482177")).toBeTruthy();
  expect(screen.queryByText(/Older TV apps show/)).toBeNull();
  expect(screen.getByText("Only approve this if you started the sign-in yourself.")).toBeTruthy();

  fireEvent.click(screen.getByRole("radio", { name: /Kids/ }));
  const pin = await screen.findByLabelText("Kids PIN");
  expect(
    (screen.getByRole("button", { name: "Approve sign-in" }) as HTMLButtonElement).disabled,
  ).toBe(true);
  fireEvent.change(pin, { target: { value: "1234" } });
  fireEvent.click(screen.getByRole("button", { name: "Approve sign-in" }));

  await screen.findByText("Done. Firefox is signing in as Kids.");
  expect(profiles.verify).toHaveBeenCalledWith("p-kids", "1234");
  expect(recorded.calls).toEqual([
    {
      op: "POST /api/v2/auth/device/approve-handoff",
      body: { code: "482177" },
      profileContext: expect.objectContaining({ profileId: "p-kids", profileToken: "kids-token" }),
    },
  ]);
  // Every Quick Connect lookup spends the account's budget: no watching.
  expect(recorded.lookups()).toBe(1);
});

it("keeps a Quick Connect request pending when the PIN is wrong", async () => {
  profiles.list = [{ id: "p-kids", name: "Kids", has_pin: true }];
  profiles.verify.mockResolvedValue({ valid: false });
  const recorded = recordQuickConnectDecisions();
  mount("/activate?code=482177");
  fireEvent.change(await screen.findByLabelText("Kids PIN"), { target: { value: "0000" } });
  fireEvent.click(screen.getByRole("button", { name: "Approve sign-in" }));
  await screen.findByText("That PIN isn't right.");
  expect(recorded.calls).toEqual([]);
});

const remotePlayback = { ...pending, client_purpose: "remote_playback", temporary: true };

it.each([
  ["a TV", "/activate?code=48217730", pending],
  [
    "Quick Connect",
    "/activate?code=482177",
    { ...pending, client_purpose: "jellyfin_quick_connect" },
  ],
])(
  "doesn't call it a failure when the person closes the code dialog for %s",
  async (_, entry, details) => {
    profiles.list = [{ id: "p-laura", name: "Laura", has_pin: false }];
    auth.profile = { id: "p-laura" };
    const closed = refusal(403, "recent_second_factor_required");
    closed.message = "Nothing was changed, because no code was entered.";
    vi.mocked(v2).mockImplementation(((op: string) =>
      op === "GET /api/v2/auth/device"
        ? Promise.resolve(details)
        : Promise.reject(closed)) as never);
    mount(entry);
    fireEvent.click(await screen.findByRole("button", { name: "Approve sign-in" }));
    expect(await screen.findByText(closed.message)).toBeTruthy();
    expect(screen.queryByText(/Try again/)).toBeNull();
  },
);

it("keeps a decline when a slower watch lookup answers after it", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  let answerWatch = () => {};
  const watch = new Promise((resolve) => {
    answerWatch = () => resolve({ ...remotePlayback, status: "approved" });
  });
  const answers: Array<unknown> = [remotePlayback, watch, { ...remotePlayback, status: "denied" }];
  vi.mocked(v2).mockImplementation(((op: string, options?: { body?: unknown }) => {
    if (op === "GET /api/v2/auth/device") return Promise.resolve(answers.shift());
    decisions.push({ op, body: options?.body });
    return Promise.resolve({ status: "denied" });
  }) as never);
  mount("/activate?code=48217730");
  await screen.findByText("Play on Living room TV?");
  // The watch lookup goes out and is still unanswered when Decline is clicked.
  await act(async () => {
    await vi.advanceTimersByTimeAsync(3000);
  });
  fireEvent.click(screen.getByRole("button", { name: "Decline" }));
  await screen.findByText("This request was declined.");
  await act(async () => answerWatch());
  expect(screen.getByText("This request was declined.")).toBeTruthy();
  expect(screen.queryByText("This request was approved in the Silo app.")).toBeNull();
});
