import { act, fireEvent, render } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";

import type { EpisodeListItem } from "@/api/types";
import EpisodeRow from "@/components/EpisodeRow";
import { OVERLAY_PRESETS } from "@/lib/overlays/presets";
import { buildDefaultPrefs, type OverlayDef } from "@/lib/overlays";

import CardOverlays from "./CardOverlays";
import { TopFittedBadge } from "./TopFittedBadge";
import type { ResolvedBadge } from "./overlayBadgeGeometry";

vi.mock("@/hooks/useOverlayPrefs", () => ({
  useOverlayPrefs: () => ({ prefs: null }),
}));

function stubRect(width: number, height = 16): DOMRect {
  return {
    x: 0,
    y: 0,
    width,
    height,
    top: 0,
    right: width,
    bottom: height,
    left: 0,
    toJSON: () => ({}),
  };
}

function makeBadge(overrides: Partial<ResolvedBadge> = {}): ResolvedBadge {
  const def: OverlayDef = {
    id: "hdr",
    category: "tech",
    label: "HDR",
    description: "HDR",
    defaultPosition: "top-left",
    defaultEnabled: true,
    iconCapable: true,
    getValue: () => "HDR10",
  };
  return {
    def,
    label: "HDR10",
    formatLines: [],
    accentColor: "#f59e0b",
    iconId: "hdr10",
    image: null,
    valueImage: null,
    valueKey: "HDR10",
    sourceMark: null,
    score: null,
    ...overrides,
  };
}

async function flushMicrotasks() {
  await act(async () => {
    await Promise.resolve();
    await Promise.resolve();
  });
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe("TopFittedBadge", () => {
  it("hides an overflowing uploaded icon on a wordmark-capable badge instead of bypassing with fitWordmark", async () => {
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (
      this: HTMLElement,
    ) {
      if (this.hasAttribute("data-card-overlays")) return stubRect(185, 278);
      if (this.hasAttribute("data-overlay-badge")) return stubRect(78);
      // Uploaded icon span (mediaRef) is wider than the available 48px slot.
      if (this.querySelector("img")) return stubRect(64);
      return stubRect(0);
    });

    const badge = makeBadge({ image: "overlay-images/wide-hdr10" });
    const { container } = render(
      <div data-card-overlays="poster">
        <TopFittedBadge
          badge={badge}
          preset={OVERLAY_PRESETS.classic}
          scalingMode="container"
          availableWidth={48}
          layerWidth={185}
        />
      </div>,
    );

    await flushMicrotasks();
    expect(container.querySelector("[data-overlay-badge]")).toBeNull();
  });

  it("does not double-scale when DOM layer width is already narrower than the initial layerWidth prop", async () => {
    const textWidth = 60;
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (
      this: HTMLElement,
    ) {
      if (this.hasAttribute("data-card-overlays")) return stubRect(96, 144);
      if (this.hasAttribute("data-overlay-badge")) return stubRect(textWidth + 10);
      if (this.textContent === "4K REMUX") return stubRect(textWidth);
      return stubRect(0);
    });
    vi.spyOn(HTMLElement.prototype, "scrollWidth", "get").mockImplementation(function (
      this: HTMLElement,
    ) {
      return this.textContent === "4K REMUX" ? textWidth : 0;
    });

    const badge = makeBadge({
      def: {
        id: "release_type",
        category: "tech",
        label: "Release",
        description: "Release",
        defaultPosition: "bottom-left",
        defaultEnabled: true,
        iconCapable: false,
        getValue: () => "4K REMUX",
      },
      label: "4K REMUX",
      iconId: null,
    });

    const { container, rerender } = render(
      <div data-card-overlays="poster">
        <TopFittedBadge
          badge={badge}
          preset={OVERLAY_PRESETS.classic}
          scalingMode="container"
          availableWidth={56}
          layerWidth={185}
        />
      </div>,
    );

    await flushMicrotasks();

    // Once CardOverlaysLayer updates layerWidth from 185 -> 96, the badge must
    // still stay condensed rather than scaling the 96px baseline down a second time.
    rerender(
      <div data-card-overlays="poster">
        <TopFittedBadge
          badge={badge}
          preset={OVERLAY_PRESETS.classic}
          scalingMode="container"
          availableWidth={56}
          layerWidth={96}
        />
      </div>,
    );
    await flushMicrotasks();

    const scaledSpan = container.querySelector<HTMLElement>("[style*='scaleX']");
    expect(scaledSpan).not.toBeNull();
  });

  it("hides when availableWidth is 0 without poisoning the baseline and recovers when revealed", async () => {
    let hidden = true;
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (
      this: HTMLElement,
    ) {
      if (hidden) return stubRect(0, 0);
      if (this.hasAttribute("data-card-overlays")) return stubRect(185, 278);
      if (this.hasAttribute("data-overlay-badge")) return stubRect(76);
      if (this.textContent === "WEB-DL") return stubRect(60);
      return stubRect(0);
    });
    vi.spyOn(HTMLElement.prototype, "scrollWidth", "get").mockImplementation(function (
      this: HTMLElement,
    ) {
      return !hidden && this.textContent === "WEB-DL" ? 60 : 0;
    });

    const badge = makeBadge({
      def: {
        id: "release_type",
        category: "tech",
        label: "Release",
        description: "Release",
        defaultPosition: "bottom-left",
        defaultEnabled: true,
        iconCapable: false,
        getValue: () => "WEB-DL",
      },
      label: "WEB-DL",
      iconId: null,
    });

    const { container, rerender } = render(
      <div data-card-overlays="poster">
        <TopFittedBadge
          badge={badge}
          preset={OVERLAY_PRESETS.classic}
          scalingMode="container"
          availableWidth={0}
          layerWidth={185}
        />
      </div>,
    );

    await flushMicrotasks();
    expect(container.querySelector("[data-overlay-badge]")).toBeNull();

    hidden = false;
    rerender(
      <div data-card-overlays="poster">
        <TopFittedBadge
          badge={badge}
          preset={OVERLAY_PRESETS.classic}
          scalingMode="container"
          availableWidth={58}
          layerWidth={185}
        />
      </div>,
    );
    await flushMicrotasks();
    await flushMicrotasks();

    const scaledSpan = container.querySelector<HTMLElement>("[style*='scaleX']");
    expect(scaledSpan).not.toBeNull();
  });

  it("propagates a late icon load error from StackedRatingBadge so TopFittedBadge refits the fallback", async () => {
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (
      this: HTMLElement,
    ) {
      if (this.hasAttribute("data-card-overlays")) return stubRect(185, 278);
      if (this.hasAttribute("data-overlay-badge")) return stubRect(110);
      if (this.querySelector("img")) return stubRect(80);
      if (this.textContent === "8.4") return stubRect(20);
      if (this.textContent === "IMDb 8.4") return stubRect(42);
      return stubRect(0);
    });
    vi.spyOn(HTMLElement.prototype, "scrollWidth", "get").mockImplementation(function (
      this: HTMLElement,
    ) {
      if (this.textContent === "8.4") return 20;
      if (this.textContent === "IMDb 8.4") return 42;
      return 0;
    });

    const ratingBadge = makeBadge({
      def: {
        id: "rating_imdb",
        category: "ratings",
        label: "IMDb",
        description: "IMDb",
        defaultPosition: "top-left",
        defaultEnabled: true,
        iconCapable: true,
        sourceMark: "IMDb",
        getValue: () => "IMDb 8.4",
        getScore: () => "8.4",
      },
      label: "IMDb 8.4",
      iconId: null,
      image: "overlay-images/wide-imdb-404",
      sourceMark: "IMDb",
      score: "8.4",
    });

    const { container } = render(
      <div data-card-overlays="poster">
        <TopFittedBadge
          badge={ratingBadge}
          preset={OVERLAY_PRESETS.classic}
          scalingMode="container"
          availableWidth={60}
          layerWidth={185}
        />
      </div>,
    );

    await flushMicrotasks();
    expect(container.querySelector("[data-overlay-stacked-rating]")).not.toBeNull();

    const img = container.querySelector("img");
    expect(img).not.toBeNull();
    fireEvent.error(img!);
    await flushMicrotasks();
    await flushMicrotasks();

    // After the wide icon 404s, "IMDb 8.4" (42px + 16px padding) fits single-line in 60px.
    expect(container.querySelector("[data-overlay-stacked-rating]")).toBeNull();
    expect(container.querySelector("[data-overlay-badge]")?.textContent).toBe("IMDb 8.4");
  });
});

describe("EpisodeRow watched indicator", () => {
  it("renders a single wide watch-status badge on the thumbnail without a duplicate title checkmark", () => {
    const episode: EpisodeListItem = {
      content_id: "ep-1",
      episode_number: 1,
      season_number: 1,
      title: "Pilot",
      overview: "",
      air_date: "2026-01-01",
      runtime: 45,
      still_url: "",
      still_thumbhash: "",
      files: [],
      user_data: { played: true },
    };

    const { container } = render(
      <MemoryRouter>
        <EpisodeRow episode={episode} />
      </MemoryRouter>,
    );

    expect(container.querySelectorAll("[data-watched-indicator='wide']")).toHaveLength(1);
    expect(container.querySelector("polyline[points='20 6 9 17 4 12']")).toBeNull();
  });
});

describe("CardOverlays bottom progress-bar clearance", () => {
  it("uses the 14px minimum floor on non-band bottom badges without mb-2", () => {
    const base = buildDefaultPrefs();
    const prefs = {
      ...base,
      preset: "classic" as const,
      items: {
        ...base.items,
        release_type: { enabled: true, position: "bottom-left" as const },
      },
    };
    const { container } = render(
      <CardOverlays data={{ release_type: "REMUX" }} prefs={prefs} hasProgressBar />,
    );
    const bottomEdge = container.querySelector<HTMLElement>("[data-overlay-edge='bottom']");
    expect(bottomEdge).not.toBeNull();
    expect(bottomEdge!.className).not.toContain("mb-2");
    expect(bottomEdge!.style.bottom).toBe(
      "max(calc(var(--card-overlay-edge-inset, 8px) * 2), calc(0.5rem + 6px))",
    );
  });
});
