// @vitest-environment jsdom
import { act, cleanup, fireEvent, render } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";

import { SOURCE_LOGO_RETRIES, SOURCE_LOGO_RETRY_MS } from "@/lib/tv/channelLogo";

import { ChannelBadge } from "./ChannelBadge";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

// Each test names its own channel: what a failed logo taught is kept for the
// page, across badges.
const logoOf = (channel: string) =>
  `/api/v2/tv/channel-logos/${channel}/0123456789abcdef0123456789abcdef?exp=1&sig=s`;
const sourceLogo = logoOf("ch-1");

function tile(container: HTMLElement) {
  return container.querySelector(".tv-channel-tile") as HTMLElement;
}

it("keeps the monogram in the tile until the logo has loaded, then shows the logo instead", () => {
  const { container } = render(
    <ChannelBadge channel={{ name: "Signal Check", logo_url: sourceLogo }} size="sm" />,
  );
  const img = container.querySelector("img")!;
  expect(tile(container).textContent).toBe("SC");
  // A source logo is asked for at one size whatever the tile, so every
  // tile of the channel on the page shares one request.
  expect(img.getAttribute("src")).toBe(`${sourceLogo}&w=128`);

  fireEvent.load(img);
  expect(tile(container).textContent).toBe("");
  expect(img.className).toContain("opacity-100");
});

it("asks again for a source logo the server was still fetching, waiting longer each time, then settles on the monogram", () => {
  vi.useFakeTimers();
  const logo = logoOf("ch-2");
  const { container } = render(<ChannelBadge channel={{ name: "Tone Lab", logo_url: logo }} />);
  fireEvent.error(container.querySelector("img")!);
  expect(container.querySelector("img")).toBeNull();
  expect(tile(container).textContent).toBe("TL");

  for (let retry = 1; retry <= SOURCE_LOGO_RETRIES; retry++) {
    act(() => vi.advanceTimersByTime(SOURCE_LOGO_RETRY_MS * 2 ** (retry - 1)));
    const again = container.querySelector("img")!;
    expect(again.getAttribute("src")).toBe(`${logo}&w=128&retry=${retry}`);
    fireEvent.error(again);
  }
  act(() => vi.advanceTimersByTime(SOURCE_LOGO_RETRY_MS * 16));
  expect(container.querySelector("img")).toBeNull();
  expect(tile(container).textContent).toBe("TL");
});

it("gives an uploaded logo one try and draws it as it is", () => {
  const uploaded = "/api/v2/artwork/tv-channel-images/ch-1/logo/w300.abc.webp?exp=1&sig=s";
  const { container } = render(
    <ChannelBadge channel={{ name: "Grey Scale", logo_url: uploaded }} />,
  );
  const img = container.querySelector("img")!;
  expect(img.getAttribute("src")).toBe(uploaded);
  fireEvent.error(img);
  expect(container.querySelector("img")).toBeNull();
  expect(tile(container).textContent).toBe("GS");
});

it("does not ask again for a logo another badge found broken", () => {
  vi.useFakeTimers();
  const logo = logoOf("ch-3");
  answered(404);
  const first = render(<ChannelBadge channel={{ name: "Pattern Works", logo_url: logo }} />);
  fireEvent.error(first.container.querySelector("img")!);
  first.unmount();

  const second = render(<ChannelBadge channel={{ name: "Pattern Works", logo_url: logo }} />);
  expect(second.container.querySelector("img")).toBeNull();
  expect(tile(second.container).textContent).toBe("PW");
});

it("does not try again a logo the server answered not found", () => {
  vi.useFakeTimers();
  const logo = logoOf("ch-4");
  // The browser's record of what the image request was answered.
  Object.defineProperty(performance, "getEntriesByName", {
    configurable: true,
    value: () => [{ responseStatus: 404 }],
  });
  try {
    const { container } = render(<ChannelBadge channel={{ name: "Sync Pulse", logo_url: logo }} />);
    fireEvent.error(container.querySelector("img")!);
    act(() => vi.advanceTimersByTime(SOURCE_LOGO_RETRY_MS * 2));
    expect(container.querySelector("img")).toBeNull();
  } finally {
    delete (performance as { getEntriesByName?: unknown }).getEntriesByName;
  }
});

/** Makes the browser's record say what the logo's request was answered. */
function answered(status: number) {
  Object.defineProperty(performance, "getEntriesByName", {
    configurable: true,
    value: () => [{ responseStatus: status }],
  });
}
afterEach(() => {
  delete (performance as { getEntriesByName?: unknown }).getEntriesByName;
});

it("asks for the same logo once for both tiles of a card", () => {
  const logo = logoOf("ch-5");
  const { container } = render(
    <>
      <ChannelBadge channel={{ name: "Color Bars", logo_url: logo }} size="xl" />
      <ChannelBadge channel={{ name: "Color Bars", logo_url: logo }} size="sm" />
    </>,
  );
  const sources = [...container.querySelectorAll("img")].map((img) => img.getAttribute("src"));
  expect(new Set(sources).size).toBe(1);
});

it("takes a refusal for the rate limit, or a logo still being fetched, as try later, never as broken", () => {
  vi.useFakeTimers();
  for (const [channel, status] of [
    ["ch-6", 429],
    ["ch-7", 503],
  ] as const) {
    const logo = logoOf(channel);
    answered(status);
    const first = render(<ChannelBadge channel={{ name: "Grey Scale", logo_url: logo }} />);
    for (let attempt = 0; attempt < 2; attempt++) {
      fireEvent.error(first.container.querySelector("img")!);
      act(() => vi.advanceTimersByTime(SOURCE_LOGO_RETRY_MS * 2 ** attempt));
      expect(first.container.querySelector("img"), `${status}: try ${attempt + 2}`).not.toBeNull();
    }
    first.unmount();
    const second = render(<ChannelBadge channel={{ name: "Grey Scale", logo_url: logo }} />);
    expect(second.container.querySelector("img"), `${status}: remembered as broken`).not.toBeNull();
    second.unmount();
  }
});

it("sets a logo on the plate the server judged, where its pixels cannot be read", () => {
  // A stored logo read from storage on another origin: the page cannot read
  // its pixels, and the server says which plate it goes on.
  const stored =
    "https://assets.example/tv-images/logos/0123/abcd/logo/original.r1.webp?X-Amz-Signature=s";
  const { container } = render(
    <ChannelBadge channel={{ name: "Night Owl", logo_url: stored, logo_tone: "dark" }} />,
  );
  expect(tile(container).dataset.logoTone).toBeUndefined();
  fireEvent.load(container.querySelector("img")!);
  expect(tile(container).dataset.logoTone).toBe("dark");
});

it("lets the channel's own colour stand over the judged plate", () => {
  const stored = "https://assets.example/tv-images/logos/4567/abcd/logo/original.r1.webp";
  const { container } = render(
    <ChannelBadge
      channel={{ name: "Red Room", logo_url: stored, logo_tone: "light", color: "red" }}
    />,
  );
  fireEvent.load(container.querySelector("img")!);
  expect(tile(container).dataset.logoTone).toBeUndefined();
});
