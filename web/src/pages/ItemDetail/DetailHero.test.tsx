/**
 * The item page names a title with its logo when the profile shows title art,
 * and falls back to the text title when that logo cannot be drawn.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { describe, expect, it, vi } from "vitest";

import DetailHero from "./DetailHero";

vi.mock("@/hooks/queries/settingValues", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/hooks/queries/settingValues")>();
  return {
    ...actual,
    useSettingValue: ((key: string, options?: object) =>
      key === "ui.title_art"
        ? { isPending: false, value: true }
        : actual.useSettingValue(key as never, options)) as typeof actual.useSettingValue,
  };
});

const LOGO = "/api/v2/artwork/movie-logo.png";

describe("DetailHero title logo", () => {
  it("falls back to the text title when the logo fails to load", () => {
    render(
      <QueryClientProvider
        client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
      >
        <MemoryRouter>
          <DetailHero title="Harbor Lights" logoUrl={LOGO} hidePoster />
        </MemoryRouter>
      </QueryClientProvider>,
    );
    const logo = () => document.querySelector(`img[src="${LOGO}"]`);
    const title = () => screen.getByRole("heading", { level: 1, name: "Harbor Lights" });
    expect(title().classList.contains("sr-only")).toBe(true);

    fireEvent.error(logo()!);

    expect(logo()).toBeNull();
    expect(title().classList.contains("sr-only")).toBe(false);
  });
});
