// @vitest-environment jsdom
import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { v2 } from "@/api/v2/request";
import { v2Problem } from "@/api/v2/problems.test-support";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { renderTvPage, reply, TEST_AUTHORITY, tvChannel } from "./adminTv.test-support";
import AdminTvChannelEditor from "./AdminTvChannelEditor";

vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => TEST_AUTHORITY,
  isCapturedProfileAuthorityActive: () => true,
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { id: 1 } }) }));
// The guard needs a data router; these tests never navigate away.
vi.mock("@/components/UnsavedChangesGuard", () => ({ UnsavedChangesGuard: () => null }));
vi.mock("@/hooks/queries/admin/libraries", () => ({
  useAdminLibraries: () => ({
    data: [{ id: 3, name: "Films", type: "movies" }],
    isError: false,
  }),
}));
vi.mock("@/hooks/queries/admin/collections", () => ({
  useAdminCollections: () => ({ data: [], isLoading: false }),
}));
vi.mock("@/components/ui/facet-value-picker", () => ({ FacetValuePicker: () => null }));

const CHANNEL = "GET /api/v2/admin/tv/channels/{channel_id}";
const PATCH = "PATCH /api/v2/admin/tv/channels/{channel_id}";

/** The channel with `seconds` stored; `write` answers the save. */
function serve(
  seconds: number,
  write: (body: Record<string, unknown>, options: unknown) => unknown,
) {
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    if (op === CHANNEL)
      return reply(options, tvChannel({ guide_min_duration_seconds: seconds }), { ETag: '"c1"' });
    if (op.startsWith("GET ")) return reply(options, { items: [], page: { has_more: false } });
    if (op !== PATCH) throw new Error(op);
    return write((options as { body: Record<string, unknown> }).body, options);
  }) as never);
}
const saved = (seconds: number) => (_body: Record<string, unknown>, options: unknown) =>
  reply(
    options,
    { ...tvChannel({ guide_min_duration_seconds: seconds }), warnings: [] },
    { ETag: '"c2"' },
  );
const writes = () =>
  vi
    .mocked(v2)
    .mock.calls.filter(([op]) => op === PATCH)
    .map(([, options]) => (options as { body: unknown }).body);
const mount = () =>
  renderTvPage(<AdminTvChannelEditor />, "/admin/live/channels/:id", "/admin/live/channels/7");
const field = () => screen.findByRole("combobox", { name: "Minimum guide duration" });
const save = () => fireEvent.click(screen.getByRole("button", { name: "Save" }));

beforeEach(() => {
  stubRadixDom();
  vi.mocked(v2).mockReset();
});
afterEach(cleanup);

it("shows the stored duration by name and says what it does", async () => {
  serve(300, saved(300));
  mount();

  expect(await field()).toHaveTextContent("5 minutes");
  expect(await field()).toHaveAccessibleDescription(
    /Groups shorter programs in a row into one guide entry/,
  );
  // Nothing to type until Custom is chosen, and nothing to save.
  expect(screen.queryByRole("textbox", { name: "seconds" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
});

it("saves a named duration, and zero as Show every program", async () => {
  serve(300, saved(0));
  mount();
  fireEvent.click(await field());
  fireEvent.click(await screen.findByRole("option", { name: "Show every program" }));
  save();

  await waitFor(() => expect(writes()).toEqual([{ guide_min_duration_seconds: 0 }]));
  expect(await field()).toHaveTextContent("Show every program");
});

it("opens Custom for a stored duration that has no name, and saves a typed one", async () => {
  serve(45, saved(90));
  mount();

  expect(await field()).toHaveTextContent("Custom");
  const seconds = screen.getByRole("textbox", { name: "seconds" });
  expect(seconds).toHaveValue("45");
  fireEvent.change(seconds, { target: { value: "90" } });
  save();

  await waitFor(() => expect(writes()).toEqual([{ guide_min_duration_seconds: 90 }]));
});

it("refuses a number the server would not take before it writes anything", async () => {
  serve(45, saved(45));
  mount();
  const seconds = await screen.findByRole("textbox", { name: "seconds" });

  for (const typed of ["3601", "-5", "2.5", "five", ""]) {
    fireEvent.change(seconds, { target: { value: typed } });
    save();
    expect(seconds).toBeInvalid();
    expect(seconds).toHaveAccessibleDescription(
      /Enter a whole number of seconds from 0 to 3,600\./,
    );
  }
  expect(writes()).toEqual([]);

  // The largest the server takes goes through.
  fireEvent.change(seconds, { target: { value: "3600" } });
  expect(seconds).not.toBeInvalid();
  save();
  await waitFor(() => expect(writes()).toEqual([{ guide_min_duration_seconds: 3600 }]));
});

it("keeps its section open while a refused number is corrected", async () => {
  serve(45, saved(45));
  mount();
  const seconds = await screen.findByRole("textbox", { name: "seconds" });
  fireEvent.change(seconds, { target: { value: "4000" } });
  save();
  const section = seconds.closest("details");
  await waitFor(() => expect(section).toHaveAttribute("open"));

  fireEvent.change(seconds, { target: { value: "400" } });
  expect(seconds).not.toBeInvalid();
  expect(section).toHaveAttribute("open");
});

it("moves focus to a refused number, as it does to a missing name", async () => {
  serve(45, saved(45));
  mount();
  const seconds = await screen.findByRole("textbox", { name: "seconds" });
  fireEvent.change(seconds, { target: { value: "4000" } });

  save();

  expect(seconds).toBeInvalid();
  expect(seconds).toHaveFocus();
  expect(writes()).toEqual([]);
});

it("shows the stored duration by its name again after Discard, not as a number under Custom", async () => {
  serve(300, saved(300));
  mount();
  fireEvent.click(await field());
  fireEvent.click(await screen.findByRole("option", { name: "Custom" }));
  fireEvent.change(screen.getByRole("textbox", { name: "seconds" }), { target: { value: "77" } });

  // The save bar's Discard, beside its Save.
  fireEvent.click(
    within(screen.getByRole("region", { name: "Save channel" })).getByRole("button", {
      name: "Discard",
    }),
  );

  expect(await field()).toHaveTextContent("5 minutes");
  expect(screen.queryByRole("textbox", { name: "seconds" })).toBeNull();
  expect(writes()).toEqual([]);
});

it("shows a duration typed under Custom by its name once it is saved, when it has one", async () => {
  serve(45, saved(600));
  mount();
  fireEvent.change(await screen.findByRole("textbox", { name: "seconds" }), {
    target: { value: "600" },
  });

  save();

  await waitFor(() => expect(writes()).toEqual([{ guide_min_duration_seconds: 600 }]));
  await waitFor(async () => expect(await field()).toHaveTextContent("10 minutes"));
  expect(screen.queryByRole("textbox", { name: "seconds" })).toBeNull();
});

it("shows the server's refusal of the duration at the field", async () => {
  serve(45, () => {
    const refused = v2Problem(422, "validation_failed", "The request did not pass validation.");
    refused.problem.errors = [
      {
        location: "body.guide_min_duration_seconds",
        code: "out_of_range",
        detail: "must be between 0 and 3600",
      },
    ];
    return Promise.reject(refused);
  });
  mount();
  const seconds = await screen.findByRole("textbox", { name: "seconds" });
  fireEvent.change(seconds, { target: { value: "120" } });
  save();

  await waitFor(() => expect(seconds).toHaveAccessibleDescription(/must be between 0 and 3600/));
  expect(seconds).toBeInvalid();
  expect(screen.getByLabelText("Name")).not.toBeInvalid();
  // Typing again clears it.
  fireEvent.change(seconds, { target: { value: "121" } });
  expect(seconds).not.toBeInvalid();
});
