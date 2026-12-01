/**
 * In the Metadata Manager the picker sits in the page, where a long grid would
 * push its Apply button off screen, so a chosen image is applied or dropped
 * from the floating save bar.
 */
import { fireEvent, render, screen, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { ItemDetail } from "@/api/types";
import ImageSelectorTab from "@/components/ImageSelectorTab";

const api = vi.hoisted(() => ({
  getAdminItemImages: vi.fn(),
  applyAdminItemImage: vi.fn(),
  uploadAdminItemImage: vi.fn(),
}));
vi.mock("@/api/v2/adminImages", () => api);

const movie = { content_id: "movie-1", type: "movie", title: "Arrival" } as unknown as ItemDetail;

function show() {
  api.getAdminItemImages.mockResolvedValue({
    images: [
      {
        provider_id: "tmdb",
        url: "/a.jpg",
        original_url: "tmdb://a.jpg",
        type: "poster",
        language: "en",
      },
      {
        provider_id: "tmdb",
        url: "/b.jpg",
        original_url: "tmdb://b.jpg",
        type: "poster",
        language: "en",
      },
    ],
    current: { poster_url: "tmdb://a.jpg" },
  });
  api.applyAdminItemImage.mockResolvedValue({ content_id: "movie-1", stored_path: "p" });
  render(
    <QueryClientProvider
      client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
    >
      <ImageSelectorTab item={movie} enabled inline />
    </QueryClientProvider>,
  );
}

describe("ImageSelectorTab inline", () => {
  beforeEach(() => vi.clearAllMocks());

  it("applies a chosen image from the save bar", async () => {
    show();
    expect(screen.queryByRole("region", { name: /Unsaved changes/ })).not.toBeInTheDocument();
    const choices = await screen.findAllByRole("button", { name: /TMDB/ });
    fireEvent.click(choices[1]!);

    const bar = await screen.findByRole("region", { name: "Unsaved changes to Arrival" });
    fireEvent.click(within(bar).getByRole("button", { name: "Apply Poster" }));
    await vi.waitFor(() => expect(api.applyAdminItemImage).toHaveBeenCalledTimes(1));
    expect(api.applyAdminItemImage).toHaveBeenCalledWith("movie-1", {
      original_url: "tmdb://b.jpg",
      type: "poster",
      provider_id: "tmdb",
    });
  });

  it("Discard drops the choice without applying it", async () => {
    show();
    const choices = await screen.findAllByRole("button", { name: /TMDB/ });
    fireEvent.click(choices[1]!);
    const bar = await screen.findByRole("region", { name: "Unsaved changes to Arrival" });
    fireEvent.click(within(bar).getByRole("button", { name: "Discard" }));

    expect(screen.queryByRole("region", { name: /Unsaved changes/ })).not.toBeInTheDocument();
    expect(api.applyAdminItemImage).not.toHaveBeenCalled();
  });
});
