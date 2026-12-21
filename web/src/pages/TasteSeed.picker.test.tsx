import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import TasteSeed from "./TasteSeed";

const onboarding = vi.hoisted(() => ({
  write: vi.fn(),
  capabilityReads: [] as ({ enabled?: boolean } | undefined)[],
}));
const answered = ["favorites", "answered"];
// The picker records the favorites onboarding task; the fetch stubs below
// answer only the picker's own requests.
vi.mock("@/hooks/queries/onboarding", () => ({
  // Still loading: the task is recorded anyway, once they resolve.
  useOnboardingCapabilities: (options?: { enabled?: boolean }) => {
    onboarding.capabilityReads.push(options);
    return { data: undefined, isPending: true };
  },
  useRecordOnboardingTask: () => onboarding.write,
}));

function openPicker() {
  setAccessToken("test-session");
  setProfileId("viewer");
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <MemoryRouter initialEntries={["/taste-seed"]}>
      <QueryClientProvider client={client}>
        <Routes>
          <Route path="/taste-seed" element={<TasteSeed />} />
          <Route path="/recommendations" element={<h1>For You</h1>} />
        </Routes>
      </QueryClientProvider>
    </MemoryRouter>,
  );
}

const items = ["Beacon", "Comet", "Echo", "Quartz"].map((title, index) => ({
  content_id: title,
  title,
  type: "movie",
  user_state: { is_favorite: index < 3 },
}));

afterEach(() => {
  cleanup();
  setProfileId(null);
  setAccessToken(null);
  vi.unstubAllGlobals();
});

it("lets the viewer retry a failed first page instead of reporting an empty library", async () => {
  vi.stubGlobal(
    "fetch",
    vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(Response.json({ title: "Unavailable" }, { status: 503 }))
      .mockResolvedValueOnce(Response.json({ items })),
  );
  openPicker();
  fireEvent.click(await screen.findByRole("button", { name: "Try again" }));
  await screen.findByRole("button", { name: /Quartz/ });
  expect(screen.getByRole("button", { name: "Done" })).toBeEnabled();
});

it("records the favorites task once a pick is added", async () => {
  onboarding.write.mockClear();
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = input instanceof Request ? input.method : init?.method;
    if (method === "POST") return Response.json({ added: 1 });
    return Response.json({ items });
  });
  openPicker();
  fireEvent.click(await screen.findByText("Quartz"));
  fireEvent.click(screen.getByRole("button", { name: "Done" }));
  await screen.findByRole("heading", { name: "For You" });
  expect(onboarding.write).toHaveBeenCalledWith(...answered);
  // Opened directly, the picker asks for the capabilities itself.
  expect(onboarding.capabilityReads.some((options) => options?.enabled !== false)).toBe(true);
});

it("records the favorites task when an addition landed before a removal failed", async () => {
  onboarding.write.mockClear();
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = input instanceof Request ? input.method : init?.method;
    if (method === "POST") return Response.json({ added: 1 });
    if (method === "DELETE") {
      return Response.json(
        {
          type: "https://siloserver.org/docs/api/v2/problems/internal_error",
          title: "Internal error",
          status: 500,
          detail: "x",
          instance: "urn:silo:request:1",
        },
        { status: 500, headers: { "Content-Type": "application/problem+json" } },
      );
    }
    return Response.json({ items });
  });
  openPicker();
  fireEvent.click(await screen.findByText("Quartz"));
  fireEvent.click(screen.getByText("Beacon"));
  fireEvent.click(screen.getByRole("button", { name: "Done" }));
  await waitFor(() => expect(onboarding.write).toHaveBeenCalledWith(...answered));
});

it("records the favorites task when the recovery confirms a lost addition", async () => {
  onboarding.write.mockClear();
  let posts = 0;
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = input instanceof Request ? input.method : init?.method;
    if (method === "POST") {
      posts++;
      throw new TypeError("response lost");
    }
    const path = new URL(input instanceof Request ? input.url : String(input), location.href)
      .pathname;
    if (path.endsWith("/personal-lists")) return Response.json({ membership_supported: true });
    if (path.endsWith("/Quartz/membership")) {
      return Response.json({ item_id: "Quartz", is_member: true });
    }
    return Response.json({ items });
  });
  openPicker();
  fireEvent.click(await screen.findByText("Quartz"));
  fireEvent.click(screen.getByRole("button", { name: "Done" }));
  const refresh = await screen.findByRole("button", { name: "Refresh" });
  await waitFor(() => expect(refresh).toBeEnabled());
  // The first save confirmed nothing, so nothing is recorded yet.
  expect(onboarding.write).not.toHaveBeenCalled();
  fireEvent.click(refresh);
  await waitFor(() => expect(onboarding.write).toHaveBeenCalledWith(...answered));
  expect(posts).toBe(1);
});

it("records the favorites task when a retry is confirmed only by its count", async () => {
  onboarding.write.mockClear();
  const unpicked = items.map((item) =>
    item.content_id === "Echo" ? { ...item, user_state: { is_favorite: false } } : item,
  );
  let posts = 0;
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = input instanceof Request ? input.method : init?.method;
    if (method === "POST") {
      posts++;
      if (posts === 1) throw new TypeError("response lost");
      // One of the two retried titles was new: no IDs, only a count.
      return Response.json({ added: 1 });
    }
    const path = new URL(input instanceof Request ? input.url : String(input), location.href)
      .pathname;
    if (path.endsWith("/personal-lists")) throw new TypeError("offline");
    return Response.json({ items: unpicked });
  });
  openPicker();
  fireEvent.click(await screen.findByText("Quartz"));
  fireEvent.click(screen.getByText("Echo"));
  fireEvent.click(screen.getByRole("button", { name: "Done" }));
  fireEvent.click(await screen.findByRole("button", { name: "Refresh" }));
  const retry = await screen.findByRole("button", { name: "Add to Favorites" });
  await waitFor(() => expect(retry).toBeEnabled());
  expect(onboarding.write).not.toHaveBeenCalled();
  fireEvent.click(retry);
  await waitFor(() => expect(onboarding.write).toHaveBeenCalledWith(...answered));
  expect(posts).toBe(2);
});
