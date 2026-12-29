import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { RateLimitConfig } from "@/api/types";
import SecurityAccessSettings from "./SecurityAccessSettings";
import { fakeSettingsForm } from "./settingsForm.test-support";

// Radix Select reads element sizes via ResizeObserver, which jsdom does not
// provide, and opens through pointer capture, which jsdom also lacks.
class ResizeObserverStub {
  observe() {}
  unobserve() {}
  disconnect() {}
}
if (typeof globalThis.ResizeObserver === "undefined") {
  (globalThis as unknown as { ResizeObserver: typeof ResizeObserverStub }).ResizeObserver =
    ResizeObserverStub;
}
if (typeof window !== "undefined" && !window.HTMLElement.prototype.hasPointerCapture) {
  window.HTMLElement.prototype.hasPointerCapture = () => false;
  window.HTMLElement.prototype.scrollIntoView = () => {};
}

const useSettingsFormMock = vi.fn();
const rateLimitConfigMock = vi.fn();
const updateRateLimitMock = vi.fn();

vi.mock("@/hooks/useSettingsForm", () => ({
  useSettingsForm: (...args: unknown[]) => useSettingsFormMock(...args),
}));

const reportUnsavedMock = vi.fn();
vi.mock("@/hooks/useUnsavedChanges", () => ({
  useReportUnsavedChanges: (dirty: boolean) => reportUnsavedMock(dirty),
}));

vi.mock("@/hooks/useRestartKeys", () => ({
  useRestartKeys: () => new Set<string>(),
}));

vi.mock("@/hooks/queries/admin/rateLimits", () => ({
  useRateLimitConfig: () => rateLimitConfigMock(),
  useUpdateRateLimitConfig: () => updateRateLimitMock(),
}));

const SERVER_CONFIG: RateLimitConfig = {
  enabled: true,
  backend: "memory",
  global_requests_per_second: 1000,
  tiers: {
    standard: { requests_per_second: 20, requests_per_minute: 1200, burst: 20 },
    elevated: { requests_per_second: 100, requests_per_minute: 6000, burst: 100 },
  },
  ip_requests_per_second: 120,
  ip_requests_per_minute: 6000,
  ip_burst: 120,
  auth_endpoints: {
    login: { requests_per_minute: 20, burst: 10 },
    signup: { requests_per_minute: 10, burst: 6 },
    setup: { requests_per_minute: 10, burst: 6 },
    password_change: { requests_per_minute: 10, burst: 5 },
    device_start: { requests_per_minute: 20, burst: 10 },
    device_lookup: { requests_per_minute: 60, burst: 20 },
    device_poll: { requests_per_minute: 120, burst: 30 },
    autoscan_webhook: { requests_per_minute: 60, burst: 30 },
  },
  active: true,
  active_backend: "memory",
  redis_available: true,
};

const makeForm = (overrides: Record<string, unknown> = {}) => fakeSettingsForm({}, overrides);

describe("SecurityAccessSettings", () => {
  beforeEach(() => {
    localStorage.clear();
    useSettingsFormMock.mockReset();
    useSettingsFormMock.mockReturnValue(makeForm());
    rateLimitConfigMock.mockReturnValue({ data: SERVER_CONFIG, isLoading: false });
    updateRateLimitMock.mockReturnValue({
      mutateAsync: vi.fn().mockResolvedValue(undefined),
      isPending: false,
      data: undefined,
    });
  });
  it("captures rate-limit intent before awaiting the preceding settings writer", async () => {
    let finish!: () => void;
    const save = vi.fn(
      () =>
        new Promise<void>((resolve) => {
          finish = resolve;
        }),
    );
    const mutateAsync = vi.fn().mockResolvedValue(undefined);
    const profileContext = { profileId: "a", authContextVersion: 1 };
    useSettingsFormMock.mockReturnValue(makeForm({ dirtyCount: 1, save }));
    updateRateLimitMock.mockReturnValue({ mutateAsync, isPending: false });
    rateLimitConfigMock.mockReturnValue({
      data: { ...SERVER_CONFIG, etag: '"a"', profileContext },
      isLoading: false,
    });
    const { rerender } = render(<SecurityAccessSettings />);
    await userEvent.click(screen.getByRole("switch", { name: /Enable rate limiting/i }));
    await userEvent.click(screen.getByRole("button", { name: /^Save$/i }));
    expect(save).toHaveBeenCalled();
    rateLimitConfigMock.mockReturnValue({
      data: {
        ...SERVER_CONFIG,
        etag: '"b"',
        profileContext: { profileId: "b", authContextVersion: 2 },
      },
      isLoading: false,
    });
    rerender(<SecurityAccessSettings />);
    finish();
    await waitFor(() =>
      expect(mutateAsync).toHaveBeenCalledWith(
        expect.objectContaining({
          config: expect.objectContaining({ enabled: false }),
          etag: '"a"',
          profileContext,
        }),
      ),
    );
  });

  it("edits the sign-in limit without touching the demo limit beside it", async () => {
    const mutateAsync = vi.fn().mockResolvedValue(undefined);
    updateRateLimitMock.mockReturnValue({ mutateAsync, isPending: false });
    const demo_login = { requests_per_minute: 25, burst: 7 };
    rateLimitConfigMock.mockReturnValue({
      data: {
        ...SERVER_CONFIG,
        etag: '"a"',
        auth_endpoints: { ...SERVER_CONFIG.auth_endpoints, demo_login },
      },
      isLoading: false,
    });
    render(<SecurityAccessSettings />);
    expect(screen.getByLabelText("Demo mode")).toHaveValue(25);
    fireEvent.change(screen.getByLabelText("Sign in"), { target: { value: "40" } });
    await userEvent.click(screen.getByRole("button", { name: /^Save$/i }));
    await waitFor(() => expect(mutateAsync).toHaveBeenCalled());
    expect(mutateAsync.mock.calls[0]![0].config.auth_endpoints).toMatchObject({
      login: { requests_per_minute: 40, burst: 10 },
      demo_login,
    });
  });

  it("offers no demo limit when the server returns none", () => {
    render(<SecurityAccessSettings />);
    expect(screen.getByLabelText("Sign in")).toBeInTheDocument();
    expect(screen.queryByLabelText("Demo mode")).not.toBeInTheDocument();
  });
});
