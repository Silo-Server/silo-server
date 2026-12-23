// @vitest-environment jsdom

import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import type { AdminDashboardLayoutResponse } from "@/api/types";
import {
  DASHBOARD_LAYOUT_SAVE_DEBOUNCE_MS,
  dashboardLayoutStorageKey,
  useDashboardLayout,
} from "./useDashboardLayout";

const ADMIN_USER_ID = 1;

const mocks = vi.hoisted(() => ({
  query: {
    data: undefined as (AdminDashboardLayoutResponse & { etag: string }) | undefined,
    isSuccess: false,
  },
  save: vi.fn(),
  reset: vi.fn(),
  userId: 1,
  // Layout writes other pages still have running (see useDashboardLayoutWrites).
  writesRunning: 0,
}));

vi.mock("@/hooks/queries/admin/dashboardLayout", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/hooks/queries/admin/dashboardLayout")>();
  const mutateCaptured = (
    intent: import("@/hooks/queries/admin/dashboardLayout").DashboardLayoutSaveIntent,
  ) => mocks.save(intent.layout);
  return {
    ...actual,
    useAdminDashboardLayout: () => mocks.query,
    useSaveAdminDashboardLayout: () => ({ mutate: mocks.save, mutateCaptured }),
    useResetAdminDashboardLayout: () => ({ mutate: mocks.reset }),
    useDashboardLayoutWrites: () => ({
      running: mocks.writesRunning,
      isRunning: () => mocks.writesRunning > 0,
    }),
  };
});

// The layout cache is keyed by the signed-in account, so every test needs an
// authenticated user; `mocks.userId` is the account the hook sees.
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ user: { id: mocks.userId } }),
}));

function storageKey(userId: number = mocks.userId): string {
  return dashboardLayoutStorageKey(userId);
}

function serverLayout(entries: unknown, updatedAt = "2026-08-26T10:00:00Z") {
  mocks.query = {
    data: { etag: '"layout-1"', layout: { version: 1, entries }, updated_at: updatedAt },
    isSuccess: true,
  };
}

function writeStored(entries: unknown, userId?: number) {
  window.localStorage.setItem(storageKey(userId), JSON.stringify({ version: 1, entries }));
}

beforeEach(() => {
  window.localStorage.clear();
  setAccessToken("synthetic-admin");
  setProfileId("profile-a");
  setProfileToken("pin-a");
  mocks.userId = ADMIN_USER_ID;
  mocks.query = { data: undefined, isSuccess: false };
  mocks.writesRunning = 0;
  mocks.save.mockReset();
  mocks.reset.mockReset();
});

afterEach(() => {
  vi.useRealTimers();
});

// A tab close or navigation inside the debounce window would otherwise drop the
// edit, and the next visit would adopt the older server copy over it.
it.each(["the page is hidden", "the dashboard closes"])(
  "sends a queued save at once when %s",
  (leave) => {
    vi.useFakeTimers();
    const saved = { id: "egress-24h", span: 6, rows: 3, range: "day" };
    writeStored([saved]);
    serverLayout([saved]);
    const { result, unmount } = renderHook(() => useDashboardLayout());
    act(() => result.current.setWidgetRange("egress-24h", "week"));
    expect(mocks.save).not.toHaveBeenCalled();

    act(() => {
      if (leave === "the page is hidden") window.dispatchEvent(new Event("pagehide"));
      else unmount();
    });

    expect(mocks.save).toHaveBeenCalledExactlyOnceWith({
      version: 1,
      entries: [{ ...saved, range: "week" }],
    });
  },
);

describe("useDashboardLayout account scoping", () => {
  const OTHER_ADMIN_USER_ID = 2;

  // Impersonation can swap the account while the dashboard stays mounted; the
  // hook must drop the old account's state — including any queued save, which
  // would otherwise upload the old arrangement under the new account — and
  // become adoptable again for the new account's server layout.
  it("resets to the new account's layout when the user changes while mounted", () => {
    vi.useFakeTimers();
    writeStored([{ id: "users", span: 4, rows: 4 }], OTHER_ADMIN_USER_ID);

    const { result, rerender } = renderHook(() => useDashboardLayout());
    act(() => {
      result.current.resizeWidget("users", { span: 8 });
    });

    mocks.userId = OTHER_ADMIN_USER_ID;
    rerender();

    expect(result.current.entries.find((entry) => entry.id === "users")).toMatchObject({
      span: 4,
      rows: 4,
    });
    act(() => {
      vi.advanceTimersByTime(DASHBOARD_LAYOUT_SAVE_DEBOUNCE_MS + 1);
    });
    expect(mocks.save).not.toHaveBeenCalled();

    // The new account's server layout is still adoptable after the switch.
    serverLayout([{ id: "users", span: 6, rows: 5 }]);
    rerender();
    expect(result.current.entries.find((entry) => entry.id === "users")).toMatchObject({
      span: 6,
      rows: 5,
    });
  });
});
