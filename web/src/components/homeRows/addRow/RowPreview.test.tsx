import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";
import { useRowPreview } from "@/hooks/queries/homeRows/useRowPreview";
import { RowPreview } from "./RowPreview";

const mocks = vi.hoisted(() => ({ request: vi.fn() }));
vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: mocks.request,
}));

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

function Strip() {
  const state = useRowPreview({ sectionType: "custom_filter", config: {} }, { kind: "home" }, true);
  return (
    <RowPreview
      title="Row"
      sectionType="custom_filter"
      state={state}
      liveLabel="Live"
      offText="Off"
    />
  );
}

function renderStrip() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <Strip />
    </QueryClientProvider>,
  );
}

describe("row form preview failures", () => {
  it("says why the server rejected the draft, without promising the row saves", async () => {
    mocks.request.mockRejectedValue(
      v2Problem(422, "validation_failed", "sort.field is not supported"),
    );
    renderStrip();

    expect(
      await screen.findByText(/sort\.field is not supported/, undefined, { timeout: 3000 }),
    ).toBeInTheDocument();
    expect(screen.queryByText(/The row still saves/)).not.toBeInTheDocument();
  });

  it("keeps the generic message for any other failure", async () => {
    mocks.request.mockRejectedValue(v2Problem(500, "internal_error", "An unexpected error."));
    renderStrip();

    expect(
      await screen.findByText("The preview didn't load. The row still saves.", undefined, {
        timeout: 3000,
      }),
    ).toBeInTheDocument();
  });
});
