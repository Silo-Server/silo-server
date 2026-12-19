import userEvent from "@testing-library/user-event";
import { cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, onTestFinished, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import {
  installPolicyStorageMocks,
  jsonResponse,
  renderWithPolicyProviders,
} from "@/pages/admin-policy/policyTestUtils";
import legacy from "../../../../contracts/api/v2/fixtures/get_admin_insights_problems_ok.json";
import page from "../../../../contracts/api/v2/fixtures/get_admin_insights_problems_page_ok.json";
import AdminInsights from "./AdminInsights";

const account = vi.hoisted(() => ({ id: 1 }));
vi.mock("@/hooks/useAuth", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/hooks/useAuth")>()),
  useOptionalAuth: () => ({ user: account }),
}));

vi.mock("./InsightsDashboardPins", () => ({
  InsightsDashboardPinsProvider: ({ children }: { children: React.ReactNode }) => children,
}));
afterEach(() => {
  cleanup();
  account.id = 1;
  capabilities.down = false;
  vi.unstubAllGlobals();
});

const capabilities = { down: false };

function openProblems({
  expireRefusals = false,
  fallback = false,
  holdFirst = false,
  holdRefresh,
  holdRefusals,
}: {
  expireRefusals?: boolean;
  fallback?: boolean;
  holdFirst?: boolean;
  holdRefresh?: Promise<void>;
  holdRefusals?: Promise<void>;
}) {
  installPolicyStorageMocks();
  setAccessToken("fixture");
  setProfileId("owner");
  const reads: URLSearchParams[] = [];
  vi.stubGlobal("fetch", async (raw: string) => {
    const { pathname, searchParams } = new URL(raw, "http://silo.test");
    if (pathname.endsWith("/capabilities") && capabilities.down)
      return new Response(null, { status: 503 });
    if (pathname.endsWith("/insights/capabilities"))
      return jsonResponse({ problems: true, problems_page: true });
    if (pathname.endsWith("/problems/page")) {
      reads.push(searchParams);
      if (fallback && reads.length > 1) return new Response(null, { status: 404 });
      if (searchParams.has("refusal_kind")) await holdRefusals;
      if (holdFirst && reads.length === 1) return new Promise<Response>(() => {});
      const paged = searchParams.has("problems_cursor") || searchParams.has("refusals_cursor");
      if (reads.length > 1 && searchParams.has("refresh") && !paged) await holdRefresh;
      const title = paged
        ? "Older session"
        : reads.length > 1 && searchParams.has("refresh")
          ? "Fresh session"
          : "First session";
      const result = {
        ...page,
        totals: { ...page.totals, refused_starts: { ...page.totals.refused_starts, fault: 1 } },
        problems: [{ ...page.problems[1], title }],
        groups_page: { has_more: false },
        problems_page: searchParams.has("problems_cursor")
          ? { has_more: false }
          : { has_more: true, next_cursor: "older-sessions" },
        refusals_page:
          expireRefusals && !paged
            ? { has_more: true, next_cursor: "older-refusals" }
            : { has_more: false },
      };
      if (expireRefusals && searchParams.get("problem_kind") === "problems")
        return jsonResponse({
          ...result,
          totals: { ...page.totals, refused_starts: { fault: 0, not_supported: 0, policy: 0 } },
          refusals: [],
          refusals_total: 0,
          refusals_truncated: false,
        });
      if (expireRefusals) result.refusals_total = 11;
      return jsonResponse(result);
    }
    if (pathname.endsWith("/insights/problems")) return jsonResponse(legacy);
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
  expect(reads.at(-1)?.get("problems_cursor")).toBe("older-sessions");
  expect(reads.at(-1)?.get("include_total")).toBe("true");
  expect(screen.getByLabelText("Next page")).toBeDisabled();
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
        q.get("problems_cursor"),
        q.get("as_of"),
        q.get("problem_kind"),
      ]),
  ).toEqual([["true", null, null, "heavy_buffering"]]);
});

it("keeps reading the report when the capability check fails during Refresh", async () => {
  openProblems({});
  await screen.findByText("First session");
  capabilities.down = true;
  fireEvent.click(screen.getByRole("button", { name: "Refresh" }));
  await screen.findByText("Fresh session");
});

it("starts a fresh read when Refresh interrupts the initial load", async () => {
  const reads = openProblems({ holdFirst: true });
  await waitFor(() => expect(reads).toHaveLength(1));
  fireEvent.click(screen.getByRole("button", { name: "Refresh" }));
  await screen.findByText("Fresh session");
});

async function revisit(reads: URLSearchParams[], id = 1, query = "") {
  cleanup();
  account.id = id;
  renderWithPolicyProviders(<AdminInsights />, ["/admin/insights?tab=problems" + query]);
  await screen.findByText(/First session|Fresh session/);
  return reads.at(-1)!;
}

it("restores only the current admin's selections on a clean visit and respects explicit links", async () => {
  const reads = openProblems({});
  await screen.findByText("First session");
  fireEvent.click(screen.getByRole("button", { name: "7d" }));
  await waitFor(() => expect(reads.at(-1)?.get("range")).toBe("7d"));
  expect((await revisit(reads, 2)).get("problem_kind")).toBeNull();
  expect((await revisit(reads, 1, "&range=90d")).get("range")).toBe("90d");
  const restored = await revisit(reads, 1);
  expect(restored.get("problem_kind")).toBe("heavy_buffering");
  expect(restored.get("range")).toBe("7d");
  fireEvent.click(screen.getByRole("button", { name: "Reset" }));
  await waitFor(() => expect(reads.at(-1)?.get("range")).toBe("30d"));
  expect((await revisit(reads, 1)).get("problem_kind")).toBeNull();
});

function setupRowsMenu() {
  for (const name of ["scrollIntoView", "hasPointerCapture"] as const) {
    if (name in HTMLElement.prototype) continue;
    Object.defineProperty(HTMLElement.prototype, name, { configurable: true, value: () => false });
    onTestFinished(() => {
      Reflect.deleteProperty(HTMLElement.prototype, name);
    });
  }
  return userEvent.setup();
}

it("ignores an open Rows menu selection while the report refreshes", async () => {
  let release!: () => void;
  const holdRefresh = new Promise<void>((resolve) => {
    release = resolve;
  });
  const reads = openProblems({ holdRefresh });
  const user = setupRowsMenu();
  await screen.findByText("First session");
  const refresh = screen.getByRole("button", { name: "Refresh" });
  const rows = screen.getAllByRole("combobox", { name: /Rows/ })[1]!;
  rows.focus();
  await user.keyboard("{Enter}");
  const option = await screen.findByRole("option", { name: "25" });
  fireEvent.click(refresh);
  await waitFor(() => expect(rows).toBeDisabled());
  await user.click(option);
  release();
  await screen.findByText("Fresh session");
  expect(reads.at(-1)?.get("problems_limit")).toBe("10");
});

it("remembers a table's size but not its page and clears sizes on Reset", async () => {
  const reads = openProblems({});
  const user = setupRowsMenu();
  await screen.findByText("First session");
  screen.getAllByRole("combobox", { name: /Rows/ })[1]!.focus();
  await user.keyboard("{Enter}");
  await user.click(await screen.findByRole("option", { name: "25" }));
  await waitFor(() => expect(reads.at(-1)?.get("problems_limit")).toBe("25"));
  await user.click(screen.getByLabelText("Next page"));
  await screen.findByText("Older session");
  const restored = await revisit(reads);
  expect(restored.get("problems_limit")).toBe("25");
  expect(restored.get("groups_limit")).toBe("10");
  expect(restored.get("problems_cursor")).toBeNull();
  await user.click(screen.getByRole("button", { name: "Reset" }));
  await waitFor(() => expect(reads.at(-1)?.get("problems_limit")).toBe("10"));
  expect((await revisit(reads)).get("problems_limit")).toBe("10");
});

it("reopens the first page when a summary repeats the current filter", async () => {
  openProblems({});
  await screen.findByText("First session");
  fireEvent.click(screen.getByLabelText("Next page"));
  await screen.findByText("Older session");
  fireEvent.click(screen.getByRole("button", { name: "Heavy buffering" }));
  await screen.findByText("First session");
  await waitFor(() => expect(document.activeElement?.textContent).toBe("Recent problems"));
});

it("keeps the session filter when following the server portion of a summary", async () => {
  let release!: () => void;
  const holdRefusals = new Promise<void>((resolve) => {
    release = resolve;
  });
  const reads = openProblems({ holdRefusals });
  fireEvent.click(await screen.findByRole("button", { name: "Problems" }));
  await waitFor(() => expect(document.activeElement?.textContent).toBe("Recent problems"));
  expect(reads.at(-1)?.get("problem_kind")).toBe("problems");
  fireEvent.click(screen.getByRole("button", { name: /refused by server/i }));
  await waitFor(() => expect(reads.at(-1)?.get("refusal_kind")).toBe("fault"));
  expect(document.activeElement?.textContent).not.toBe("Refused starts");
  release();
  await waitFor(() => expect(document.activeElement?.textContent).toBe("Refused starts"));
  expect(reads.at(-1)?.get("problem_kind")).toBe("problems");
});

it("does not jump to unfiltered rows if an older server answers a summary click", async () => {
  openProblems({ fallback: true });
  fireEvent.click(await screen.findByRole("button", { name: "Problems" }));
  await waitFor(() => expect(screen.queryByRole("button", { name: "Heavy buffering" })).toBeNull());
  expect(document.activeElement?.textContent).not.toBe("Recent problems");
  expect(screen.getByText(/server doesn’t support this feature/i)).toBeTruthy();
});

it("releases the report cutoff when all refusals expire on a later page", async () => {
  const reads = openProblems({ expireRefusals: true });
  await screen.findByText("First session");
  fireEvent.click(screen.getAllByLabelText("Next page").at(-1)!);
  await screen.findByText("Older session");
  expect(reads.at(-1)?.get("refusals_cursor")).toBe("older-refusals");
  fireEvent.click(screen.getByRole("button", { name: "Problems" }));
  await waitFor(() => expect(screen.queryByRole("heading", { name: "Refused starts" })).toBeNull());
  await waitFor(() => expect(reads.at(-1)?.get("refusals_cursor")).toBeNull());
  expect(reads.at(-1)?.has("as_of")).toBe(false);
});
