// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import type { TVProgramSummary } from "@/api/v2/tv";
import { CHANNEL_COLORS } from "@/lib/tv/channelColor";

import { ProgramArtwork } from "./ProgramArtwork";

afterEach(cleanup);

const wash = () => screen.getByTestId("artwork-channel-fallback");

describe("a programme's picture when the programme has none", () => {
  it("is the channel's logo, large, on a plate", () => {
    render(
      <ProgramArtwork
        summary={undefined}
        channel={{ name: "Harbour One", logo_url: "/logos/h1.png" }}
      />,
    );
    const tile = wash().querySelector(".tv-channel-tile")!;
    expect(tile.querySelector("img")).toHaveAttribute("src", "/logos/h1.png");
    expect(tile.className).toMatch(/size-\[min\(7rem,46cqw\)\]/);
    expect(wash()).toHaveAttribute("data-plate", "logo");
  });

  it("gives a channel with neither logo nor colour one of the theme's colours, always the same one", () => {
    const colorOf = (name: string) => {
      cleanup();
      render(<ProgramArtwork summary={undefined} channel={{ name }} />);
      return wash().getAttribute("data-channel-color");
    };
    const names = [
      "Harbour One",
      "Garden Channel",
      "Daily News",
      "Nature Hour",
      "Kids",
      "Cinema",
      "Music Box",
      "Coast",
    ];
    const colors = names.map(colorOf);
    for (const color of colors) expect(CHANNEL_COLORS).toContain(color);
    expect(new Set(colors).size).toBeGreaterThan(3);
    expect(names.map(colorOf)).toEqual(colors);
    expect(wash()).toHaveTextContent("CO");
  });

  it("keeps a colour the channel was given", () => {
    render(<ProgramArtwork summary={undefined} channel={{ name: "Harbour One", color: "teal" }} />);
    expect(wash()).toHaveAttribute("data-channel-color", "teal");
  });

  it("is the programme's own picture when it has one: from the library, or from the guide, over the channel until it loads", () => {
    const summary = { backdrop_url: "/art/backdrop.jpg" } as TVProgramSummary;
    render(
      <ProgramArtwork
        summary={summary}
        channel={{ name: "Harbour One", logo_url: "/logos/h1.png" }}
      />,
    );
    expect(screen.getByTestId("artwork-image")).toHaveAttribute("src", "/art/backdrop.jpg");
    fireEvent.load(screen.getByTestId("artwork-image"));
    expect(screen.queryByTestId("artwork-channel-fallback")).toBeNull();
    cleanup();
    render(
      <ProgramArtwork
        summary={undefined}
        image="/api/v2/tv/program-icons/p1"
        channel={{ name: "Harbour One", logo_url: "/logos/h1.png" }}
      />,
    );
    expect(screen.getByTestId("artwork-image")).toHaveAttribute(
      "src",
      "/api/v2/tv/program-icons/p1",
    );
    expect(wash()).toBeInTheDocument();
    fireEvent.load(screen.getByTestId("artwork-image"));
    expect(screen.queryByTestId("artwork-channel-fallback")).toBeNull();
  });
});

describe("a programme's picture from its guide", () => {
  const image = "/api/v2/tv/program-images/p-1/0123456789abcdef0123456789abcdef?exp=1&sig=s";

  it("offers the browser each width the server keeps, for the box's size", () => {
    render(<ProgramArtwork summary={undefined} image={image} sizes="78px" />);
    const img = screen.getByTestId("artwork-image");
    expect(img).toHaveAttribute("src", `${image}&w=640`);
    expect(img.getAttribute("srcset")).toBe(
      `${image}&w=320 320w, ${image}&w=640 640w, ${image}&w=1280 1280w`,
    );
    expect(img).toHaveAttribute("sizes", "78px");
  });

  it("shows the channel under it until it loads", () => {
    const own = image.replace("p-1", "p-loads");
    render(<ProgramArtwork summary={undefined} channel={{ name: "Harbour One" }} image={own} />);
    expect(wash()).toBeInTheDocument();
    fireEvent.load(screen.getByTestId("artwork-image"));
    expect(screen.queryByTestId("artwork-channel-fallback")).toBeNull();
  });

  it("asks again for one the server is still fetching, a few times, then leaves the channel", () => {
    vi.useFakeTimers();
    try {
      const own = image.replace("p-1", "p-cold");
      render(<ProgramArtwork summary={undefined} channel={{ name: "Harbour One" }} image={own} />);
      for (const [wait, retry] of [
        [3000, 1],
        [6000, 2],
        [12000, 3],
      ]) {
        fireEvent.error(screen.getByTestId("artwork-image"));
        // Not asked again at once, and never an empty box meanwhile.
        expect(screen.queryByTestId("artwork-image")).toBeNull();
        expect(wash()).toBeInTheDocument();
        act(() => vi.advanceTimersByTime(wait!));
        expect(screen.getByTestId("artwork-image").getAttribute("src")).toContain(`retry=${retry}`);
      }
      fireEvent.error(screen.getByTestId("artwork-image"));
      act(() => vi.advanceTimersByTime(60_000));
      expect(screen.queryByTestId("artwork-image")).toBeNull();
      expect(wash()).toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });

  it("stops at once on one the server has not got, for every box on the page", () => {
    const own = image.replace("p-1", "p-missing");
    // The browser's record of what the image request was answered.
    Object.defineProperty(performance, "getEntriesByName", {
      configurable: true,
      value: () => [{ responseStatus: 404 }],
    });
    try {
      render(<ProgramArtwork summary={undefined} channel={{ name: "Harbour One" }} image={own} />);
      fireEvent.error(screen.getByTestId("artwork-image"));
      expect(screen.queryByTestId("artwork-image")).toBeNull();
      cleanup();
      render(<ProgramArtwork summary={undefined} channel={{ name: "Harbour One" }} image={own} />);
      expect(screen.queryByTestId("artwork-image")).toBeNull();
    } finally {
      delete (performance as { getEntriesByName?: unknown }).getEntriesByName;
    }
  });

  it("gives way to the library's artwork", () => {
    const summary: TVProgramSummary = {
      media_item_id: "m",
      type: "movie",
      title: "Night Train",
      genres: [],
      backdrop_url: "/artwork/night-train.jpg",
    };
    render(<ProgramArtwork summary={summary} image={image} />);
    const img = screen.getByTestId("artwork-image");
    expect(img).toHaveAttribute("src", "/artwork/night-train.jpg");
    expect(img).not.toHaveAttribute("srcset");
  });
});
