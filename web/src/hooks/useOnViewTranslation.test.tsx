import { act, renderHook } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

const mocks = vi.hoisted(() => ({
  v2: vi.fn(() => Promise.resolve({})),
  mode: "auto",
}));

vi.mock("@/api/v2/request", () => ({
  v2: (...args: unknown[]) => mocks.v2(...(args as [])),
}));

vi.mock("@/hooks/queries/metadataAI", () => ({
  useMetadataAIStatus: () => ({ data: { enabled: true, on_view: mocks.mode } }),
}));

import { useOnViewTranslation } from "./useOnViewTranslation";

function wrapper({ children }: { children: ReactNode }) {
  return <QueryClientProvider client={new QueryClient()}>{children}</QueryClientProvider>;
}

describe("useOnViewTranslation", () => {
  afterEach(() => {
    vi.useRealTimers();
    mocks.v2.mockClear();
    mocks.mode = "auto";
  });

  it("lets the button retry after a failed request", async () => {
    mocks.mode = "button";
    mocks.v2.mockImplementationOnce(() => Promise.reject(new Error("offline")));
    const { result } = renderHook(
      () => useOnViewTranslation({ content_id: "movie-1", pending_translation_language: "de" }),
      { wrapper },
    );
    await act(async () => result.current.onTranslate?.());
    expect(result.current.translating).toBe(false);
    expect(result.current.onTranslate).toBeTypeOf("function");
    act(() => result.current.onTranslate?.());
    expect(mocks.v2).toHaveBeenCalledTimes(2);
    expect(result.current.translating).toBe(true);
  });

  it("stops the slow refresh after its limit", () => {
    vi.useFakeTimers();
    const client = new QueryClient();
    const invalidate = vi.spyOn(client, "invalidateQueries");
    renderHook(
      () => useOnViewTranslation({ content_id: "season-1", pending_translation_language: "de" }),
      {
        wrapper: ({ children }: { children: ReactNode }) => (
          <QueryClientProvider client={client}>{children}</QueryClientProvider>
        ),
      },
    );
    // The 45-second wait, then the five-minute slow refresh.
    act(() => vi.advanceTimersByTime(45_000 + 5 * 60_000 + 20_000));
    const atLimit = invalidate.mock.calls.length;
    act(() => vi.advanceTimersByTime(60_000));
    expect(invalidate.mock.calls.length).toBe(atLimit);
  });
});
