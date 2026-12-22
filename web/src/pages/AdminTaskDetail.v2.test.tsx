// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, cleanup, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, Routes, Route } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken } from "@/api/client";
import { installPolicyStorageMocks, jsonResponse } from "@/pages/admin-policy/policyTestUtils";
import { adminKeys } from "@/hooks/queries/keys";
import { AppIntlProvider, createAppIntl } from "@/i18n";
import { ENGLISH_APP_LOCALE, setAppLocale } from "@/lib/appLocale";
import AdminTaskDetail from "./AdminTaskDetail";

beforeEach(() => {
  installPolicyStorageMocks();
  setAccessToken("access");
});
afterEach(() => {
  cleanup();
  setAppLocale(ENGLISH_APP_LOCALE);
  vi.unstubAllGlobals();
});
it("keeps the original schedule guard and draft after412 until explicit revision adoption", async () => {
  let reads = 0;
  const writes: Array<{ etag: string | null; body: unknown }> = [];
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async (url, init) => {
      const path = String(url);
      if (path.endsWith("/triggers")) {
        if (init?.method === "PUT") {
          writes.push({
            etag: new Headers(init.headers).get("If-Match"),
            body: JSON.parse(String(init.body)),
          });
          if (writes.length === 1)
            return jsonResponse(
              {
                type: "https://siloserver.org/docs/api/v2/problems/precondition_failed",
                title: "Precondition failed",
                status: 412,
                detail: "Schedule changed",
              },
              412,
            );
          return jsonResponse({ task_key: "fixture", triggers: [] });
        }
        reads++;
        return new Response(
          JSON.stringify({
            task_key: "fixture",
            triggers: [{ type: "interval", interval_ms: reads === 1 ? 1000 : 60_000 }],
          }),
          {
            status: 200,
            headers: { "Content-Type": "application/json", ETag: `"revision-${reads}"` },
          },
        );
      }
      if (path.includes("/history")) return jsonResponse({ items: [], page: { has_more: false } });
      return jsonResponse({
        key: "fixture",
        name: "Fixture task",
        description: "Task description",
        category: "system",
        state: "idle",
        progress: 0,
        manual_only: false,
        triggers: [],
        execution_scope: "process",
      });
    }),
  );
  render(
    <QueryClientProvider
      client={
        new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: 2 } } })
      }
    >
      <MemoryRouter initialEntries={["/admin/tasks/fixture"]}>
        <Routes>
          <Route path="/admin/tasks/:key" element={<AdminTaskDetail />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
  fireEvent.click(await screen.findByRole("button", { name: "Edit Schedule" }));
  const input = (await screen.findAllByRole("spinbutton"))[0]!;
  fireEvent.change(input, { target: { value: "3" } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByRole("button", { name: "Review current schedule" });
  expect(writes).toEqual([
    { etag: '"revision-1"', body: { triggers: [{ type: "interval", interval_ms: 3000 }] } },
  ]);
  expect((input as HTMLInputElement).value).toBe("3");
  expect((screen.getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(true);
  fireEvent.click(screen.getByRole("button", { name: "Review current schedule" }));
  fireEvent.click(
    await screen.findByRole("button", { name: "Use this revision and keep my draft" }),
  );
  expect(writes).toHaveLength(1);
  expect((input as HTMLInputElement).value).toBe("3");
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(writes).toHaveLength(2));
  expect(writes[1]).toEqual({
    etag: '"revision-2"',
    body: { triggers: [{ type: "interval", interval_ms: 3000 }] },
  });
});

it("lets a refetch's 404 replace a task that was already cached", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async () =>
      jsonResponse(
        {
          type: "https://siloserver.org/docs/api/v2/problems/not_found",
          title: "Not Found",
          status: 404,
          detail: "Task not found",
        },
        404,
      ),
    ),
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(adminKeys.task("retired"), {
    key: "retired",
    name: "Retired task",
    description: "Gone after an update",
    category: "system",
    state: "idle",
    progress: 0,
    manual_only: false,
    triggers: [],
    execution_scope: "process",
  });
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={["/admin/tasks/retired"]}>
        <Routes>
          <Route path="/admin/tasks/:key" element={<AdminTaskDetail />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );

  expect(
    await screen.findByRole("heading", { level: 1, name: "Task not found" }),
  ).toBeInTheDocument();
  expect(screen.queryByText("Retired task")).not.toBeInTheDocument();
});

function renderScheduleEditor(
  triggers: Array<{ type: "interval"; interval_ms: number; max_runtime_ms?: number }>,
) {
  const writes: unknown[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async (url, init) => {
      const path = String(url);
      if (path.endsWith("/triggers")) {
        if (init?.method === "PUT") {
          writes.push(JSON.parse(String(init.body)));
          return jsonResponse({ task_key: "fixture", triggers: [] });
        }
        return new Response(JSON.stringify({ task_key: "fixture", triggers }), {
          status: 200,
          headers: { "Content-Type": "application/json", ETag: '"revision-1"' },
        });
      }
      if (path.includes("/history")) return jsonResponse({ items: [], page: { has_more: false } });
      return jsonResponse({
        key: "fixture",
        name: "Fixture task",
        description: "Task description",
        category: "system",
        state: "idle",
        progress: 0,
        manual_only: false,
        triggers: [],
        execution_scope: "process",
      });
    }),
  );
  render(
    <QueryClientProvider
      client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
    >
      <MemoryRouter initialEntries={["/admin/tasks/fixture"]}>
        <Routes>
          <Route path="/admin/tasks/:key" element={<AdminTaskDetail />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return writes;
}

it("keeps a typed interval in the unit the admin picked, and an emptied box empty", async () => {
  const writes = renderScheduleEditor([{ type: "interval", interval_ms: 120_000 }]);
  fireEvent.click(await screen.findByRole("button", { name: "Edit Schedule" }));
  // Each row has an interval box and a max runtime box.
  const input = (await screen.findAllByRole("spinbutton"))[0] as HTMLInputElement;
  const save = screen.getByRole("button", { name: "Save" }) as HTMLButtonElement;

  fireEvent.change(input, { target: { value: "60" } });
  expect(input.value).toBe("60");
  expect(screen.getAllByRole("combobox")[1]).toHaveTextContent("Minutes");

  fireEvent.change(input, { target: { value: "" } });
  expect(input.value).toBe("");
  expect(save.disabled).toBe(true);

  fireEvent.change(input, { target: { value: "90" } });
  fireEvent.click(save);
  await waitFor(() => expect(writes).toHaveLength(1));
  expect(writes[0]).toEqual({ triggers: [{ type: "interval", interval_ms: 5_400_000 }] });
});

it("keeps each row's unit when a row above it is removed", async () => {
  renderScheduleEditor([
    { type: "interval", interval_ms: 120_000 },
    { type: "interval", interval_ms: 7_200_000 },
  ]);
  fireEvent.click(await screen.findByRole("button", { name: "Edit Schedule" }));
  await screen.findAllByRole("spinbutton");
  // The row's remove button is icon-only, so it has no accessible name.
  fireEvent.click(screen.getAllByRole("button", { name: "" })[0]!);

  expect((screen.getAllByRole("spinbutton")[0] as HTMLInputElement).value).toBe("2");
  expect(screen.getAllByRole("combobox")[1]).toHaveTextContent("Hours");
});

it("keeps a typed Max runtime as typed, and shows a stored one rounded", async () => {
  const writes = renderScheduleEditor([
    { type: "interval", interval_ms: 120_000, max_runtime_ms: 74_075 },
  ]);
  fireEvent.click(await screen.findByRole("button", { name: "Edit Schedule" }));
  const box = (await screen.findByPlaceholderText("None")) as HTMLInputElement;
  expect(box.value).toBe("1.23458");

  // A negative limit is saved as 0 (no limit), so the box shows 0.
  fireEvent.change(box, { target: { value: "-5" } });
  expect(box.value).toBe("0");

  // So is a positive one under half a millisecond, once the admin leaves the box.
  fireEvent.change(box, { target: { value: "0.000008" } });
  expect(box.value).toBe("0.000008");
  fireEvent.blur(box);
  expect(box.value).toBe("0");

  const typed = "1.23456";
  for (let i = 1; i <= typed.length; i++) {
    fireEvent.change(box, { target: { value: typed.slice(0, i) } });
  }
  expect(box.value).toBe("1.23456");
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(writes).toHaveLength(1));
  expect(writes[0]).toEqual({
    triggers: [{ type: "interval", interval_ms: 120_000, max_runtime_ms: 74_074 }],
  });
});

it("says in the interface language that a run reached its max runtime", async () => {
  setAppLocale({ ...ENGLISH_APP_LOCALE, language: "de", catalog: "de", formatLocale: "de" });
  const run = {
    task_key: "fixture",
    started_at: "2026-12-01T10:00:00Z",
    completed_at: "2026-12-01T10:01:30Z",
    status: "cancelled",
    duration_ms: 90_000,
  };
  const stopped = {
    ...run,
    error_message: "Stopped after reaching the max runtime of 1m30s",
    stop_reason: "max_runtime",
    max_runtime_ms: 90_000,
  };
  const otherReason = { ...run, error_message: "Some other reason", stop_reason: "added_later" };
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async (url) =>
      String(url).includes("/history")
        ? jsonResponse({
            items: [
              { ...stopped, id: "2" },
              { ...otherReason, id: "1" },
            ],
            page: { has_more: false },
          })
        : jsonResponse({
            key: "fixture",
            name: "Fixture task",
            description: "Task description",
            category: "system",
            state: "idle",
            progress: 0,
            manual_only: false,
            triggers: [],
            execution_scope: "process",
          }),
    ),
  );
  render(
    <AppIntlProvider
      intl={createAppIntl("de", {
        "web.admin.common.taskStatus.cancelled": [{ type: 0, value: "abgebrochen" }],
        "web.admin.common.taskStatus.maxRuntimeReached": [
          { type: 0, value: "Gestoppt nach " },
          { type: 1, value: "limit" },
        ],
      })}
    >
      <QueryClientProvider
        client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
      >
        <MemoryRouter initialEntries={["/admin/tasks/fixture"]}>
          <Routes>
            <Route path="/admin/tasks/:key" element={<AdminTaskDetail />} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>
    </AppIntlProvider>,
  );

  const reason = "Gestoppt nach 1 Min., 30 Sek.";
  const badge = (await screen.findAllByText("abgebrochen"))[0]!;
  expect(screen.getByRole("cell", { name: reason })).toBeInTheDocument();
  expect(screen.getByRole("cell", { name: "Some other reason" })).toBeInTheDocument();
  fireEvent.focus(badge.parentElement!);
  expect(await screen.findByRole("tooltip")).toHaveTextContent(reason);
});
