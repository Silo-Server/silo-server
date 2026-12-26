import { fireEvent, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  MINUTE,
  onAir,
  playerFor,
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

const header = () => within(screen.getByTestId("channel-hud"));
describe("a program's year in the player", () => {
  it("follows the title in the header, in what is read aloud, and in what is up next", async () => {
    const end = Date.now() + 40 * MINUTE;
    server.tunes.set("ch-2", [onAir("a", 4217, end)]);
    // The channel's own read names the same program, with its summary, and what follows.
    server.channelNow.set("ch-2", { id: "a", title: "Program a", year: 2001 });
    server.upcoming.set("ch-2", () => [
      { title: "The Late Film", startMs: end, endMs: end + 90 * MINUTE, year: 1974 },
    ]);

    renderPage("/live/watch/ch-2");
    await playerFor("a");

    expect(await header().findByText("Program a (2001)")).toBeInTheDocument();
    expect(header().getByText("The Late Film (1974)")).toBeInTheDocument();
    expect(screen.getByRole("status")).toHaveTextContent("Program a (2001)");
    // One request for the channel: no read for the year alone, and none of the guide.
    expect(server.channelQueries).toHaveLength(1);
    expect(server.guideQueries).toHaveLength(0);
  });

  it("takes the year from the tune's own answer, before and without the channel's read", async () => {
    const end = Date.now() + 40 * MINUTE;
    server.tunes.set("ch-2", [
      () => ({
        ...onAir("a", 4217, end)(),
        program: { ...onAir("a", 4217, end)().program!, year: 1957 },
      }),
    ]);
    // The channel's read names the program with no year of its own.
    server.channelNow.set("ch-2", { id: "a", title: "Program a" });

    renderPage("/live/watch/ch-2");
    await playerFor("a");

    expect(await header().findByText("Program a (1957)")).toBeInTheDocument();
    expect(screen.getByRole("status")).toHaveTextContent("Program a (1957)");
  });

  it("leaves the title alone where no year is known, and adds none twice", async () => {
    const end = Date.now() + 40 * MINUTE;
    server.tunes.set("ch-2", [
      () => ({
        ...onAir("a", 4217, end)(),
        program: { ...onAir("a", 4217, end)().program!, title: "Old Film (1931)" },
      }),
    ]);
    server.channelNow.set("ch-2", { id: "a", title: "Old Film (1931)", year: 1931 });
    // No year for the film that follows it, and a zero after that is no year.
    server.upcoming.set("ch-2", () => [
      { title: "The Late Film", startMs: end, endMs: end + 90 * MINUTE, year: 0 },
    ]);

    renderPage("/live/watch/ch-2");
    await playerFor("a");

    expect(await header().findByText("The Late Film")).toBeInTheDocument();
    expect(header().getByText("Old Film (1931)")).toBeInTheDocument();
    expect(header().queryByText(/\(0\)|\(\)|\(1931\) \(1931\)/)).toBeNull();
  });

  it("is on the channel switcher's cards", async () => {
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 40 * MINUTE)]);
    server.onNowYears.set("ch-1", 1988);
    renderPage("/live/watch/ch-2");
    await playerFor("a");

    fireEvent.click(screen.getByRole("button", { name: "Channels" }));

    const tray = within(await screen.findByRole("dialog", { name: "Channels" }));
    expect(await tray.findByText("On ch-1 (1988)")).toBeInTheDocument();
    // A program with no year is named by its title alone.
    expect(tray.getByText("On ch-2")).toBeInTheDocument();
  });
});
