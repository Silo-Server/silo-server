// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";

import type { TVOnNowItem } from "@/api/v2/tv";

import { ContinueWatching } from "./ContinueWatching";

vi.mock("react-router", () => ({ Link: ({ children }: { children: unknown }) => children }));
afterEach(cleanup);

const NOW = Date.parse("2026-12-08T20:30:00Z");

it("draws the program on now over the picture its guide names", () => {
  const image = "/api/v2/tv/program-images/p-1/0123456789abcdef0123456789abcdef?exp=1&sig=s";
  const item = {
    channel: {
      id: "ch-1",
      name: "Harbour One",
      mode: "live",
      tags: [],
      favorite: false,
      listed: true,
    },
    now: {
      program: {
        id: "p-1",
        channel_id: "ch-1",
        title: "Night Train",
        start_at: "2026-12-08T20:00:00Z",
        end_at: "2026-12-08T21:00:00Z",
        categories: [],
        is_live: false,
        is_new: false,
        image_url: image,
      },
    },
  } as unknown as TVOnNowItem;
  render(<ContinueWatching item={item} nowMs={NOW} timeZone="UTC" onDetails={() => {}} />);
  expect(screen.getByTestId("artwork-image").getAttribute("src")).toContain(
    "/api/v2/tv/program-images/p-1/",
  );
});
