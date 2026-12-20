// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { SessionAppCode } from "@/api/v2/appCodes";
import { expectNoLinkCarrying } from "./codeLinkGuard.test-support";
import { V2ProblemError } from "@/api/v2/request";
import { SETUP_STATUS_GRACE_MS, SETUP_STATUS_POLL_MS, SetupCodeStep } from "./SetupCodeStep";

const state = vi.hoisted(() => ({
  readAppCodeStatus: vi.fn(),
  v2: vi.fn(),
}));
vi.mock("@/api/v2/appCodes", () => ({ readAppCodeStatus: state.readAppCodeStatus }));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: state.v2,
}));
vi.mock("react-qr-code", async () =>
  (await import("@/components/appKeys/codeLinkGuard.test-support")).qrCodeMock(),
);

const code = {
  code: "2t5oNw5THx0tyCc3SnhX0kz2PYJup7MIdr0Mmx9ps0o",
  expires_in: 600,
  server_address: "https://media.example.com",
  link_allowed: true,
  id: "6f1c2b9e-3d4a-4f5b-8c7d-9e0f1a2b3c4d",
} as unknown as SessionAppCode;

let client: QueryClient;

function mount(onRenew = vi.fn(), expiresAt = Date.now() + 600_000) {
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <MemoryRouter>
      <QueryClientProvider client={client}>
        <SetupCodeStep appCode={code} expiresAt={expiresAt} onRenew={onRenew} renewing={false} />
      </QueryClientProvider>
    </MemoryRouter>,
  );
  return onRenew;
}

beforeEach(() => {
  state.readAppCodeStatus.mockReset();
  state.v2.mockReset();
});
afterEach(() => {
  cleanup();
});

// The panel shows the scan code (never a link) until the Silo app redeems it.
it("shows the scan code while the code is unused", async () => {
  state.readAppCodeStatus.mockResolvedValue({
    state: "pending",
    expires_at: "2026-12-19T01:10:00Z",
  });
  mount();
  expect(
    await screen.findByRole("heading", { name: "Scan this with your phone or tablet" }),
  ).toBeTruthy();
  expect(state.readAppCodeStatus).toHaveBeenCalledWith(code.id, expect.anything());
  expectNoLinkCarrying(document.body, code.code);
});

// Once used, the panel names the device and lets a person who didn't scan
// it remove that device's key.
it("names the device that used the code and removes it on Not you", async () => {
  state.readAppCodeStatus.mockResolvedValue({
    state: "used",
    expires_at: "2026-12-19T01:10:00Z",
    used_at: "2026-12-19T01:02:00Z",
    device: { id: "0c5f1a52-7e0c-4f0e-9f43-2f1f6f0c7d11", name: "Alex's iPhone", platform: "ios" },
  });
  state.v2.mockResolvedValue(undefined);
  const onRenew = mount();
  const invalidate = vi.spyOn(client, "invalidateQueries");
  expect(await screen.findByRole("heading", { name: "Alex's iPhone is set up" })).toBeTruthy();
  // The device list below picks up the new device without a manual refresh.
  expect(invalidate).toHaveBeenCalledWith({ queryKey: ["own-app-keys"] });
  expect(screen.getByText("Used by Alex's iPhone.")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Not you? Remove it" }));
  await waitFor(() =>
    expect(state.v2).toHaveBeenCalledWith("POST /api/v2/auth/app-codes/{id}/undo", {
      path: { id: code.id },
      retryAuthentication: false,
    }),
  );
  expect(
    await screen.findByRole("heading", { name: "Alex's iPhone was removed and signed out." }),
  ).toBeTruthy();
  // The undo removes the device, not what it set up: the panel says so and
  // points to where the rest is reviewed.
  expect(screen.getByText(/set up while it was signed in/)).toBeTruthy();
  expect(screen.getByRole("link", { name: "Your Devices" }).getAttribute("href")).toBe(
    "/settings/sessions#devices",
  );
  expect(screen.getByRole("link", { name: "Signed-in sessions" }).getAttribute("href")).toBe(
    "/settings/sessions",
  );
  fireEvent.click(screen.getByRole("button", { name: "Set up another device" }));
  expect(onRenew).toHaveBeenCalledTimes(1);
});

// A failed first read must not stop the panel from noticing the redeem.
it("keeps polling after a failed read", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  try {
    state.readAppCodeStatus.mockRejectedValueOnce(new Error("network")).mockResolvedValue({
      state: "used",
      expires_at: "2026-12-19T01:10:00Z",
      used_at: "2026-12-19T01:02:00Z",
      device: { id: "0c5f1a52-7e0c-4f0e-9f43-2f1f6f0c7d11", name: "Pixel", platform: "android" },
    });
    mount();
    await waitFor(() => expect(state.readAppCodeStatus).toHaveBeenCalledTimes(1));
    await vi.advanceTimersByTimeAsync(SETUP_STATUS_POLL_MS + 100);
    expect(await screen.findByRole("heading", { name: "Pixel is set up" })).toBeTruthy();
  } finally {
    vi.useRealTimers();
  }
});

// The server's "expired" ends the code at once, even before the local clock does.
it("shows the expired step when the server says so", async () => {
  state.readAppCodeStatus.mockResolvedValue({
    state: "expired",
    expires_at: "2026-12-19T01:10:00Z",
  });
  const onRenew = mount();
  fireEvent.click(await screen.findByRole("button", { name: "Get a new code" }));
  expect(onRenew).toHaveBeenCalledTimes(1);
});

// When the scanner's account key was replaced before the undo, the panel says
// removing the device may not be enough.
it("warns when the account key changed after the setup", async () => {
  state.readAppCodeStatus.mockResolvedValue({
    state: "used",
    expires_at: "2026-12-19T01:10:00Z",
    used_at: "2026-12-19T01:02:00Z",
    device: { id: "0c5f1a52-7e0c-4f0e-9f43-2f1f6f0c7d11", name: "Alex's iPhone", platform: "ios" },
  });
  state.v2.mockResolvedValue({ person_key_replaced: true });
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Not you? Remove it" }));
  expect((await screen.findByRole("alert")).textContent).toContain("Your account key changed");
});

// "expired" is not final during the grace: a redeem that spent the code just
// before its deadline shows up when it commits.
it("keeps asking after the deadline and shows a late redeem", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  try {
    state.readAppCodeStatus
      .mockResolvedValueOnce({ state: "expired", expires_at: "2026-12-19T01:10:00Z" })
      .mockResolvedValue({
        state: "used",
        expires_at: "2026-12-19T01:10:00Z",
        used_at: "2026-12-19T01:09:59Z",
        device: { id: "0c5f1a52-7e0c-4f0e-9f43-2f1f6f0c7d11", name: "Late phone", platform: "ios" },
      });
    mount();
    await waitFor(() => expect(state.readAppCodeStatus).toHaveBeenCalledTimes(1));
    await vi.advanceTimersByTimeAsync(SETUP_STATUS_POLL_MS + 100);
    expect(await screen.findByRole("heading", { name: "Late phone is set up" })).toBeTruthy();
  } finally {
    vi.useRealTimers();
  }
});

// A code the server cleaned up can't be undone; retrying is no use, the
// device list is.
it("points to the device list when the setup can no longer be undone", async () => {
  state.readAppCodeStatus.mockResolvedValue({
    state: "used",
    expires_at: "2026-12-19T01:10:00Z",
    used_at: "2026-12-19T01:02:00Z",
    device: { id: "0c5f1a52-7e0c-4f0e-9f43-2f1f6f0c7d11", name: "Alex's iPhone", platform: "ios" },
  });
  state.v2.mockRejectedValue(
    new V2ProblemError("undoAppCodeSetup", {
      type: "https://siloserver.org/docs/api/v2/problems/app_code_invalid",
      title: "App code invalid",
      status: 404,
      detail: "gone",
      instance: "urn:silo:request:test",
    }),
  );
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Not you? Remove it" }));
  expect((await screen.findByRole("alert")).textContent).toContain("check your account key");
  expect(screen.queryByRole("button", { name: "Not you? Remove it" })).toBeNull();
});

// Past the code's deadline and the whole grace, with every read failing, the
// outcome is unknown: the person can check again and see a late redeem.
it("offers to check again once the grace is over", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  try {
    state.readAppCodeStatus.mockRejectedValue(new Error("network"));
    mount(vi.fn(), Date.now() + 1_000);
    await vi.advanceTimersByTimeAsync(1_000 + SETUP_STATUS_GRACE_MS + SETUP_STATUS_POLL_MS);
    const calls = state.readAppCodeStatus.mock.calls.length;
    await vi.advanceTimersByTimeAsync(SETUP_STATUS_POLL_MS * 3);
    expect(state.readAppCodeStatus.mock.calls.length).toBe(calls);
    state.readAppCodeStatus.mockResolvedValue({
      state: "used",
      expires_at: "2026-12-19T01:10:00Z",
      used_at: "2026-12-19T01:10:20Z",
      device: { id: "0c5f1a52-7e0c-4f0e-9f43-2f1f6f0c7d11", name: "Late phone", platform: "ios" },
    });
    fireEvent.click(await screen.findByRole("button", { name: "Already scanned it? Check again" }));
    expect(await screen.findByRole("heading", { name: "Late phone is set up" })).toBeTruthy();
  } finally {
    vi.useRealTimers();
  }
});

// An app without app keys trades the code for a session: the panel names
// that session's device, and Not you signs it out through the same undo.
it("names the session a sign-in with the code opened and signs it out on Not you", async () => {
  state.readAppCodeStatus.mockResolvedValue({
    state: "used",
    expires_at: "2026-12-19T01:10:00Z",
    used_at: "2026-12-19T01:02:00Z",
    session: {
      id: "4b0f8f7e-9b7e-4f4f-9c55-1c8a3c1f2a10",
      device_name: "Alex's Pixel",
      platform: "android",
    },
  });
  state.v2.mockResolvedValue({ person_key_replaced: false });
  mount();
  expect(await screen.findByRole("heading", { name: "Alex's Pixel is set up" })).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Not you? Remove it" }));
  await waitFor(() =>
    expect(state.v2).toHaveBeenCalledWith("POST /api/v2/auth/app-codes/{id}/undo", {
      path: { id: code.id },
      retryAuthentication: false,
    }),
  );
  expect(
    await screen.findByRole("heading", { name: "Alex's Pixel was removed and signed out." }),
  ).toBeTruthy();
  // That session could set nothing up, so there's nothing left to review.
  expect(screen.queryByText(/set up while it was signed in/)).toBeNull();
});
