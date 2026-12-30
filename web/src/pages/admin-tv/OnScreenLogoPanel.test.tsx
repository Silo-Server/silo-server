// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router";
import { toast } from "sonner";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import { DEFAULT_ON_SCREEN_LOGO } from "@/lib/tv/onScreenLogo";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { reply, TEST_AUTHORITY, tvChannel } from "./adminTv.test-support";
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
vi.mock("@/hooks/useTVTimeZone", () => ({ useTVTimeZone: () => ({ timeZone: "UTC" }) }));
vi.mock("@/hooks/queries/admin/libraries", () => ({
  useAdminLibraries: () => ({ data: [], isError: false }),
}));
vi.mock("@/hooks/queries/admin/collections", () => ({
  useAdminCollections: () => ({ data: [], isLoading: false, isError: false }),
}));

const CHANNEL = "GET /api/v2/admin/tv/channels/{channel_id}";
const NUMBERS = "GET /api/v2/admin/tv/channel-numbers";
const PATCH = "PATCH /api/v2/admin/tv/channels/{channel_id}";
const LOGO = "PUT /api/v2/admin/tv/channels/{channel_id}/logo";
const REMOVE_SCREEN_LOGO = "DELETE /api/v2/admin/tv/channels/{channel_id}/on-screen-logo";
const SCREEN_LOGO = "PUT /api/v2/admin/tv/channels/{channel_id}/on-screen-logo";

function serve({
  channel,
  refuse = {},
  elsewhere,
}: {
  channel: ReturnType<typeof tvChannel>;
  refuse?: Record<string, unknown>;
  /** The channel as another admin has left it since: what a later read answers. */
  elsewhere?: () => ReturnType<typeof tvChannel> | undefined;
}) {
  let version = 1;
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    if (Object.hasOwn(refuse, op)) return Promise.reject(refuse[op]);
    const etag = `"c${++version}"`;
    if (op === CHANNEL) return reply(options, elsewhere?.() ?? channel, { ETag: '"c1"' });
    if (op === NUMBERS) return reply(options, { in_use: false, used_by: [] });
    if (op === SCREEN_LOGO)
      return reply(options, { ...channel, on_screen_logo_url: "/mark.webp" }, { ETag: etag });
    if (op === REMOVE_SCREEN_LOGO) return Promise.resolve(undefined);
    if (op === PATCH) {
      const { body } = options as { body: object };
      const written = { warnings: [], number_in_use: false, number_used_by: [] };
      return reply(options, { ...channel, ...body, ...written }, { ETag: etag });
    }
    if (op.startsWith("GET ")) return reply(options, { items: [], page: { has_more: false } });
    throw new Error(op);
  }) as never);
}

const bodies = (op: string) =>
  vi
    .mocked(v2)
    .mock.calls.filter(([called]) => called === op)
    .map(([, options]) => (options as { body: Record<string, unknown> }).body);

function open(entry: string) {
  const router = createMemoryRouter(
    [{ path: "/admin/live/channels/:id", element: <AdminTvChannelEditor /> }],
    { initialEntries: [entry] },
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
}
const saveBar = () => screen.getByRole("region", { name: "Save channel" });

beforeEach(() => {
  stubRadixDom();
  vi.mocked(v2).mockReset();
  vi.mocked(toast.success).mockReset();
});
afterEach(cleanup);

async function stageScreenImage() {
  await screen.findByRole("switch", { name: "Show while watching" });
  fireEvent.change(screen.getByLabelText("Upload image", { selector: "input" }), {
    target: { files: [new File(["png"], "mark.png", { type: "image/png" })] },
  });
}

it("turns the on-screen logo on with a look that can be stored, and saves it whole", async () => {
  serve({ channel: tvChannel() });
  open("/admin/live/channels/7");

  fireEvent.click(await screen.findByRole("switch", { name: "Show while watching" }));
  expect(screen.getByText(/This channel has no logo yet/)).toBeInTheDocument();
  fireEvent.keyDown(screen.getByRole("slider", { name: "Distance from the bottom" }), {
    key: "ArrowRight",
  });
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));

  await waitFor(() => expect(bodies(PATCH)).toHaveLength(1));
  expect(bodies(PATCH)).toEqual([
    { on_screen_logo: { ...DEFAULT_ON_SCREEN_LOGO, margin_y_percent: 5 } },
  ]);
});

it("saves an image just for the screen on its own, and shows it in place of the logo", async () => {
  serve({
    channel: tvChannel({
      logo_url: "/logo.webp",
      on_screen_logo: DEFAULT_ON_SCREEN_LOGO,
    }),
  });
  open("/admin/live/channels/7");

  expect(
    await screen.findByText("Using channel’s logo. Upload a different image here."),
  ).toBeInTheDocument();
  const image = new File(["png"], "mark.png", { type: "image/png" });
  fireEvent.change(screen.getByLabelText("Upload image", { selector: "input" }), {
    target: { files: [image] },
  });
  expect(screen.getByText(/mark\.png/)).toBeInTheDocument();
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));

  // Once stored, nothing is left to save, and the logo itself was not written.
  expect(await screen.findByText("Using an uploaded image.")).toBeInTheDocument();
  const sent = vi.mocked(v2).mock.calls.map(([op]) => op as string);
  expect(sent.filter((op) => op === SCREEN_LOGO)).toHaveLength(1);
  expect(sent).not.toContain(LOGO);
});

it("says that an on-screen image changed by another admin would be replaced by the one staged here", async () => {
  let changed = false;
  const stored = (url: string) =>
    tvChannel({ on_screen_logo: DEFAULT_ON_SCREEN_LOGO, on_screen_logo_url: url });
  serve({
    channel: stored("/on-screen/first?sig=1"),
    refuse: { [SCREEN_LOGO]: v2Problem(412, "precondition_failed", "stale") },
    elsewhere: () => (changed ? stored("/on-screen/second?sig=2") : undefined),
  });
  open("/admin/live/channels/7");
  await stageScreenImage();
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));
  changed = true;
  fireEvent.click(await screen.findByRole("button", { name: "Reload latest version" }));

  expect(await screen.findByText(/Another admin also edited On-screen logo/i)).toBeVisible();
});

it("says why an on-screen image was refused after the logo was turned off", async () => {
  const refused = v2Problem(422, "validation_failed", "Invalid image.");
  refused.problem.errors = [
    { location: "body.image", code: "invalid", detail: "The file is not a supported image." },
  ];
  serve({
    channel: tvChannel({ on_screen_logo: DEFAULT_ON_SCREEN_LOGO }),
    refuse: { [SCREEN_LOGO]: refused },
  });
  open("/admin/live/channels/7");
  await stageScreenImage();
  fireEvent.click(screen.getByRole("switch", { name: "Show while watching" }));
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));

  expect(await screen.findByText("The file is not a supported image.")).toBeVisible();
});

it("keeps a logo set up and left off, and names that part of the page as unsaved", async () => {
  serve({ channel: tvChannel() });
  open("/admin/live/channels/7");

  const shown = await screen.findByRole("switch", { name: "Show while watching" });
  fireEvent.click(shown);
  fireEvent.keyDown(screen.getByRole("slider", { name: "Opacity" }), { key: "ArrowRight" });
  fireEvent.click(shown);
  expect(within(saveBar()).getByText("Unsaved: On-screen logo")).toBeInTheDocument();
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));

  await waitFor(() => expect(bodies(PATCH)).toHaveLength(1));
  expect(bodies(PATCH)).toEqual([
    { on_screen_logo: { ...DEFAULT_ON_SCREEN_LOGO, enabled: false, opacity_percent: 65 } },
  ]);
});

it("does not say the logo is gone when the on-screen image was removed and the reload failed", async () => {
  const refuse: Record<string, unknown> = {};
  serve({
    channel: tvChannel({
      logo_url: "/logo.webp",
      on_screen_logo: DEFAULT_ON_SCREEN_LOGO,
      on_screen_logo_url: "/mark.webp",
    }),
    refuse,
  });
  open("/admin/live/channels/7");
  fireEvent.click(await screen.findByRole("button", { name: "Use channel’s logo" }));
  refuse[CHANNEL] = v2Problem(500, "internal_error", "The read broke.");
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));

  expect(await screen.findByText(/^Uploaded on-screen logo removed/)).toBeVisible();
  expect(toast.success).not.toHaveBeenCalled();
});
