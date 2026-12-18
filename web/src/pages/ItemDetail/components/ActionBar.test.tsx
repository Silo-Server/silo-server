import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import { makeFileVersion } from "../itemDetail.test-support";
import ActionBar, { type ActionBarProps } from "./ActionBar";

const startPlayback = vi.fn();

vi.mock("@/playback/watchPlaybackContext", () => ({
  useWatchPlaybackController: () => ({
    startPlayback,
  }),
}));

vi.mock("@/hooks/queries/issues", () => ({
  useIssueStatus: () => ({ data: undefined }),
}));

function renderActionBar(props: ActionBarProps) {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter>
        <ActionBar {...props} />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

describe("ActionBar Resume progress shading", () => {
  afterEach(() => {
    cleanup();
    startPlayback.mockReset();
  });

  it("shades the elapsed portion behind the Resume icon and label and preserves playback click", () => {
    renderActionBar({
      playHref: "/watch/ep-1",
      playLabel: "Resume S1·E2",
      playProgress: 50,
    });

    const button = screen.getByRole("button", { name: "Resume S1·E2" });
    const shade = button.querySelector<HTMLElement>("[data-resume-progress]");
    expect(shade).not.toBeNull();
    expect(shade?.style.width).toBe("50%");
    expect(shade?.getAttribute("aria-hidden")).toBe("true");
    // Shade precedes the icon and label in DOM order so it paints behind them.
    expect(button.firstElementChild).toBe(shade);

    fireEvent.click(button);
    expect(startPlayback).toHaveBeenCalledTimes(1);
    expect(startPlayback.mock.calls[0]?.[0]).toMatchObject({ contentId: "ep-1" });
  });

  it("leaves Play and invalid or boundary progress values unshaded", () => {
    for (const playProgress of [undefined, 0, 100, Number.NaN, -10]) {
      renderActionBar({
        playHref: "/watch/movie-1",
        playLabel: "Play",
        playProgress,
      });

      const button = screen.getByRole("button", { name: "Play" });
      expect(button.querySelector("[data-resume-progress]")).toBeNull();
      cleanup();
    }
  });

  it("keeps the shaded Resume button readable on compact mobile layout", () => {
    renderActionBar({
      compactMobile: true,
      reportKind: "episode",
      playHref: "/watch/ep-2",
      playLabel: "Resume",
      playProgress: 35,
    });

    const button = screen.getByRole("button", { name: /Resume/ });
    const shade = button.querySelector<HTMLElement>("[data-resume-progress]");
    const track = button.querySelector<HTMLElement>("[data-resume-progress-track]");
    const fill = button.querySelector<HTMLElement>("[data-resume-progress-fill]");
    expect(shade).not.toBeNull();
    expect(shade?.style.width).toBe("35%");
    expect(track?.className).toContain("inset-x-4");
    expect(fill?.style.width).toBe("35%");
    expect(button.className).toContain("overflow-hidden");
    expect(button.className).toContain("rounded-full");
  });

  it("renders distinct inset track percentages for 1%, 90%, and 99%", () => {
    const widths: string[] = [];
    for (const playProgress of [1, 90, 99]) {
      renderActionBar({
        playHref: "/watch/ep-3",
        playLabel: "Resume",
        playProgress,
      });
      const fill = screen
        .getByRole("button", { name: "Resume" })
        .querySelector<HTMLElement>("[data-resume-progress-fill]");
      expect(fill).not.toBeNull();
      expect(fill?.className).toContain("min-w-1");
      widths.push(fill!.style.width);
      cleanup();
    }
    expect(widths).toEqual(["1%", "90%", "99%"]);
  });

  it("preserves selected-version playback click when Resume is shaded", () => {
    const theatrical = makeFileVersion({ file_id: 1, edition_key: "theatrical" });
    const directors = makeFileVersion({ file_id: 2, edition_key: "directors" });
    renderActionBar({
      contentId: "movie-1",
      playHref: "/watch/movie-1",
      playLabel: "Resume",
      playProgress: 50,
      selectedVersion: theatrical,
      versions: [theatrical, directors],
    });

    const button = screen.getByRole("button", { name: "Resume" });
    expect(button.querySelector("[data-resume-progress]")).not.toBeNull();

    fireEvent.click(button);
    expect(startPlayback).toHaveBeenCalledTimes(1);
    expect(startPlayback.mock.calls[0]?.[0]).toMatchObject({
      contentId: "movie-1",
      fileId: 1,
      restart: false,
    });
  });
});
