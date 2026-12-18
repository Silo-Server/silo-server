import { cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import {
  installPolicyStorageMocks,
  jsonResponse,
  renderWithPolicyProviders,
} from "@/pages/admin-policy/policyTestUtils";
import page from "../../../../contracts/api/v2/fixtures/get_admin_insights_problems_page_ok.json";
import AdminInsights from "./AdminInsights";

vi.mock("./InsightsDashboardPins", () => ({
  InsightsDashboardPinsProvider: ({ children }: { children: React.ReactNode }) => children,
}));
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function openProblems({
  holdFirst = false,
  holdRefresh,
}: {
  holdFirst?: boolean;
  holdRefresh?: Promise<void>;
}) {
  installPolicyStorageMocks();
  setAccessToken("fixture");
  setProfileId("owner");
  const reads: URLSearchParams[] = [];
  vi.stubGlobal("fetch", async (raw: string) => {
    const { pathname, searchParams } = new URL(raw, "http://silo.test");
    if (pathname.endsWith("/insights/capabilities")) return jsonResponse({ problems: true });
    if (pathname.endsWith("/problems/capabilities"))
      return jsonResponse({ available: true, allowed: true, state: "available" });
    if (pathname.endsWith("/problems/page")) {
      reads.push(searchParams);
      if (holdFirst && reads.length === 1) return new Promise<Response>(() => {});
      if (reads.length > 1 && searchParams.has("refresh") && !searchParams.has("as_of"))
        await holdRefresh;
      const title = searchParams.has("as_of")
        ? "Older session"
        : reads.length > 1 && searchParams.has("refresh")
          ? "Fresh session"
          : "First session";
      return jsonResponse({ ...page, problems: [{ ...page.problems[1], title }] });
    }
    return jsonResponse([]);
  });
  renderWithPolicyProviders(<AdminInsights />, [
    "/admin/insights?tab=problems&problem_kind=heavy_buffering",
  ]);
  return reads;
}

it("refreshes the cached first page without a cutoff when a later page is open", async () => {
  let release!: () => void;
  const holdRefresh = new Promise<void>((resolve) => {
    release = resolve;
  });
  const reads = openProblems({ holdRefresh });
  await screen.findByText("First session");
  fireEvent.click(screen.getByLabelText("Next page"));
  await screen.findByText("Older session");
  const before = reads.length;
  fireEvent.click(screen.getByRole("button", { name: "Refresh" }));
  await waitFor(() => expect(reads).toHaveLength(before + 1));
  await screen.findByText("First session");
  fireEvent.click(screen.getByLabelText("Next page"));
  release();
  await screen.findByText("Fresh session");
  expect(
    reads
      .slice(before)
      .map((q) => [
        q.get("refresh"),
        q.get("problems_offset"),
        q.get("as_of"),
        q.get("problem_kind"),
      ]),
  ).toEqual([["true", "0", null, "heavy_buffering"]]);
});

it("starts a fresh read when Refresh interrupts the initial load", async () => {
  const reads = openProblems({ holdFirst: true });
  await waitFor(() => expect(reads).toHaveLength(1));
  fireEvent.click(screen.getByRole("button", { name: "Refresh" }));
  await screen.findByText("Fresh session");
});
