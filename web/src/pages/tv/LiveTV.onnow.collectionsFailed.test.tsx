import { screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  channel,
  cleanupLiveTVHarness,
  MINUTE,
  renderLiveTV,
  resetLiveTVHarness,
  server,
  slot,
} from "./LiveTV.test-support";
import LiveTV from "./LiveTV";

// The collections read fails, every try, until the test lets it answer.
const state = vi.hoisted(() => ({ collectionsReads: 0, failCollections: true }));

vi.mock("sonner", async () => (await import("./LiveTV.test-support")).sonnerMock());
vi.mock("@/api/v2/tv", async (importOriginal) => {
  const base = await (await import("./LiveTV.test-support")).tvApiMock(importOriginal);
  return {
    ...base,
    readTVCollections: async (...args: unknown[]) => {
      state.collectionsReads++;
      if (state.failCollections) throw new TypeError("collections unavailable");
      return (base.readTVCollections as (...a: unknown[]) => unknown)(...args);
    },
  };
});
vi.mock("@/hooks/queries/settingValues", async () =>
  (await import("./LiveTV.test-support")).settingValuesMock(),
);
vi.mock("@/hooks/useCurrentProfile", async () =>
  (await import("./LiveTV.test-support")).currentProfileMock(),
);
vi.mock("@/hooks/useTVTimeZone", async () =>
  (await import("./LiveTV.test-support")).tvTimeZoneMock(),
);
vi.mock("@/components/tv/CollectionsDialog", async () =>
  (await import("./LiveTV.test-support")).collectionsDialogMock(),
);
vi.mock("@/components/tv/TimeZoneDialog", async () =>
  (await import("./LiveTV.test-support")).timeZoneDialogMock(),
);
vi.mock("@tanstack/react-virtual", async () =>
  (await import("./LiveTV.test-support")).virtualMock(),
);

function lineup(favorites: number) {
  const at = Date.now();
  const all = Array.from({ length: 60 }, (_, n) => ({
    channel: channel(`ch-${n}`, `Channel ${n}`, String(n + 1), { favorite: n < favorites }),
    now: slot(`Show ${n}`, at - 10 * MINUTE, at + 50 * MINUTE),
  }));
  server.onNow = [all];
  server.channelTotal = 60;
}

beforeEach(() => {
  resetLiveTVHarness();
  state.collectionsReads = 0;
  state.failCollections = true;
});
afterEach(cleanupLiveTVHarness);

describe("On Now when the collections cannot be read", () => {
  it("shows channel cards when it cannot lay out shelves", async () => {
    lineup(0);
    renderLiveTV(<LiveTV />);
    await screen.findByRole("article", { name: "Show 0" }, { timeout: 8_000 });
    expect(state.collectionsReads).toBe(3);
    expect(screen.queryByRole("status", { name: "Loading what’s on…" })).toBeNull();
  }, 15_000);

  it("says the other channels could not be read beside the favorites, and reads them when asked", async () => {
    lineup(2);
    renderLiveTV(<LiveTV />);
    const alert = await screen.findByRole("alert", {}, { timeout: 8_000 });
    expect(screen.getByRole("region", { name: "Favorites" })).toBeInTheDocument();
    state.failCollections = false;
    within(alert).getByRole("button", { name: "Try again" }).click();
    await screen.findByRole("region", { name: "Other channels" }, { timeout: 8_000 });
    expect(screen.queryByRole("alert")).toBeNull();
  }, 20_000);
});
