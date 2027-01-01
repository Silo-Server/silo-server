import { act, cleanup, fireEvent, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { DEFAULT_ON_SCREEN_LOGO } from "@/lib/tv/onScreenLogo";
import {
  advance,
  channel,
  MINUTE,
  onAir,
  playerFor,
  players,
  renderWatch,
  resetWatchHarness,
  server,
} from "./TVWatch.test-support";
import TVWatch from "./TVWatch";

// The harness is in TVWatch.test-support.tsx; the mocks are declared here
// because vi.mock applies to the file that calls it.
vi.mock("sonner", async () => (await import("./TVWatch.test-support")).sonnerMock());
vi.mock("@/api/v2/tv", async (importOriginal) =>
  (await import("./TVWatch.test-support")).tvApiMock(importOriginal),
);
vi.mock("@/hooks/queries/items", async () => (await import("./TVWatch.test-support")).itemsMock());
vi.mock("@/hooks/queries/settingValues", async () =>
  (await import("./TVWatch.test-support")).settingValuesMock(),
);
vi.mock("@/hooks/queries/qualityPreference", async () =>
  (await import("./TVWatch.test-support")).qualityPreferenceMock(),
);
vi.mock("@/hooks/queries/seekPreferences", async () =>
  (await import("./TVWatch.test-support")).seekPreferencesMock(),
);
vi.mock("@/hooks/useCurrentProfile", async () =>
  (await import("./TVWatch.test-support")).currentProfileMock(),
);
vi.mock("@/playback/watchPlaybackContext", async () =>
  (await import("./TVWatch.test-support")).watchPlaybackMock(),
);
vi.mock("@/playback/PlaybackConfigProvider", async () =>
  (await import("./TVWatch.test-support")).playerConfigMock(),
);
vi.mock("@/playback/playbackQualitySettings", async () =>
  (await import("./TVWatch.test-support")).qualitySettingsMock(),
);
vi.mock("@/pages/watchRouteHelpers", async () =>
  (await import("./TVWatch.test-support")).watchRouteMock(),
);
vi.mock("@/player/components/WatchPage", async () =>
  (await import("./TVWatch.test-support")).watchPageMock(),
);

const renderPage = (path: string, state?: object) => renderWatch(<TVWatch />, path, state);

beforeEach(resetWatchHarness);
afterEach(() => {
  vi.useRealTimers();
});

const logo = () => document.querySelector("[data-on-screen-logo]");

const again = () => {
  cleanup();
  resetWatchHarness();
};

/** Tunes a channel whose logo comes up for its first 20 seconds, at `position`. */
async function watch(position: number, controlsVisible = false, show_on_tune = false) {
  server.channels = [
    {
      ...channel("ch-1", "One", "1"),
      on_screen_logo_url: "/logo.webp",
      on_screen_logo: {
        ...DEFAULT_ON_SCREEN_LOGO,
        every_seconds: 600,
        show_seconds: 20,
        show_on_tune,
      },
    },
  ];
  server.tunes.set("ch-1", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);
  players.controlsVisible = controlsVisible;
  players.position = position;
  renderPage("/live/watch/ch-1");
  await playerFor("a");
}

it("shows the channel's logo by where the picture is, and only without the controls", async () => {
  await watch(5);
  expect(logo()).toHaveAttribute("data-on-screen-logo", "up");
  again();
  await watch(30);
  expect(logo()).toHaveAttribute("data-on-screen-logo", "off");
  again();
  await watch(5, true);
  expect(logo()).toHaveAttribute("data-on-screen-logo", "off");
});

it("draws no logo for a viewer who turned them off, and drops one that does not load", async () => {
  await watch(5);
  act(() => void fireEvent.error(logo()!.querySelector("img")!));
  expect(logo()).toBeNull();
  again();
  server.logosOnScreen = false;
  await watch(5);
  expect(logo()).toBeNull();
  again();
  // Nor for one whose choice could not be read: they may have turned them off.
  server.logosOnScreen = undefined;
  await watch(5);
  expect(logo()).toBeNull();
});

it("shows the logo once on tuning in, and not again for the channel's next program", async () => {
  await watch(100, false, true);
  await waitFor(() => expect(logo()).toHaveAttribute("data-on-screen-logo", "up"));
  await advance(21_000);
  expect(logo()).toHaveAttribute("data-on-screen-logo", "off");

  server.tunes.set("ch-1", [onAir("b", 4218, Date.now() + 60 * MINUTE)]);
  await advance(30 * MINUTE);
  await playerFor("b");
  expect(logo()).toHaveAttribute("data-on-screen-logo", "off");
});
