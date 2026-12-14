import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import { issueKeys } from "@/hooks/queries/keys";
import { ReportProblemDialog } from "./ReportProblemDialog";

beforeEach(() => {
  setAccessToken("viewer");
  setProfileId("owner");
  setProfileToken(null);
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const problem = () =>
  new Response(JSON.stringify({ status: 500, title: "Internal", code: "internal_error" }), {
    status: 500,
    headers: { "Content-Type": "application/problem+json" },
  });

const created = () =>
  new Response(
    JSON.stringify({
      id: "r1",
      issue_id: "i1",
      status: "open",
      category: "audio",
      receipt: false,
      target: { kind: "episode", content_id: "ep1" },
      version: null,
      description: "",
      playback_attached: true,
      resolved_at: null,
      created_at: "2026-11-28T00:00:00.000Z",
      updated_at: "2026-11-28T00:00:00.000Z",
    }),
    { status: 201, headers: { "Content-Type": "application/json" } },
  );

const trackerStatus = (trackerCategories: string[] = []) =>
  new Response(
    JSON.stringify({
      state: "available",
      allowed: true,
      categories: ["video", "audio"],
      comments_supported: true,
      shared_with_tracker: true,
      tracker_categories: trackerCategories,
    }),
    { status: 200, headers: { "Content-Type": "application/json" } },
  );

it("names the episode and timestamp, retries with one submission id and sends the playback", async () => {
  const creates = [problem(), created()];
  const fetch = vi.fn(async (input: RequestInfo | URL, _init?: RequestInit) =>
    String(input).includes("/issues/status") ? trackerStatus() : creates.shift()!,
  );
  vi.stubGlobal("fetch", fetch);
  render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter>
        <ReportProblemDialog
          open
          onOpenChange={() => {}}
          target={{ kind: "episode", contentId: "ep1" }}
          subject={{
            kind: "episode",
            content_id: "ep1",
            title: "1883",
            season_number: 1,
            episode_number: 2,
            episode_title: "Behind Us, a Cliff",
          }}
          categories={["video", "audio"]}
          playback={{ sessionId: "sess-1", positionMs: 754_321.6, fileId: "4411" }}
        />
      </MemoryRouter>
    </QueryClientProvider>,
  );

  expect(screen.getByText("1883 · S01E02 · Behind Us, a Cliff · at 12:34")).toBeTruthy();
  // The note says what goes with the report, and that it also goes to the tracker.
  await screen.findByRole("dialog", {
    description: /^Playback details .* also sent, with your name, to the issue tracker/,
  });
  fireEvent.click(screen.getByRole("button", { name: "Audio" }));
  fireEvent.click(screen.getByRole("button", { name: "Report issue" }));
  await screen.findByRole("alert");
  fireEvent.click(screen.getByRole("button", { name: "Report issue" }));
  await screen.findByRole("link", { name: "View issue" });

  const bodies = fetch.mock.calls
    .filter(([input]) => !String(input).includes("/issues/status"))
    .map(([, init]) => JSON.parse((init as RequestInit).body as string));
  expect(bodies).toHaveLength(2);
  expect(bodies[0].submission_id).toBeTruthy();
  expect(bodies[1].submission_id).toBe(bodies[0].submission_id);
  expect(bodies[1]).toMatchObject({
    target: { kind: "episode", content_id: "ep1" },
    category: "audio",
    playback_session_id: "sess-1",
    position_ms: 754322,
    media_file_id: "4411",
  });
});

it("won't send until it has read where the report goes", async () => {
  let statusFails = true;
  let statusHeld = Promise.resolve();
  const fetch = vi.fn(async (input: RequestInfo | URL, _init?: RequestInit) => {
    if (String(input).includes("/issues/status")) {
      await statusHeld;
      return statusFails ? problem() : trackerStatus();
    }
    return created();
  });
  vi.stubGlobal("fetch", fetch);
  const client = new QueryClient();
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <ReportProblemDialog
          open
          onOpenChange={() => {}}
          target={{ kind: "movie", contentId: "m1" }}
          categories={["video", "audio"]}
        />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  fireEvent.click(screen.getByRole("button", { name: "Audio" }));
  const retry = await screen.findByRole("button", { name: "Try again" });
  expect((screen.getByRole("button", { name: "Report issue" }) as HTMLButtonElement).disabled).toBe(
    true,
  );
  // Without a read it says nothing about who can see the report, but the
  // live region the sentence goes into is already there, so it is announced.
  const announcer = screen
    .getByRole("dialog", { description: "Details about this title are included." })
    .querySelector('[aria-live="polite"]');
  expect(announcer?.textContent).toBe("");
  statusFails = false;
  fireEvent.click(retry);
  await screen.findByRole("dialog", {
    description:
      /^Details about this title are included\. .*also sent, with your name, to the issue tracker/,
  });
  expect(announcer?.textContent).toMatch(/also sent, with your name/);
  expect((screen.getByRole("button", { name: "Report issue" }) as HTMLButtonElement).disabled).toBe(
    false,
  );
  // A background refresh keeps the sentence rather than blanking it.
  let answer = () => {};
  statusHeld = new Promise((resolve) => (answer = resolve));
  void client.refetchQueries();
  await vi.waitFor(() =>
    expect(
      (screen.getByRole("button", { name: "Report issue" }) as HTMLButtonElement).disabled,
    ).toBe(true),
  );
  expect(announcer?.textContent).toMatch(/also sent, with your name/);
  answer();
});

it("says nothing about who can see the report while its read waits for the network", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => trackerStatus()),
  );
  const client = new QueryClient();
  // Read before the tracker was switched on, then the connection drops.
  client.setQueryData(issueKeys.status(), {
    ...(await trackerStatus().json()),
    shared_with_tracker: false,
  });
  onlineManager.setOnline(false);
  try {
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter>
          <ReportProblemDialog
            open
            onOpenChange={() => {}}
            target={{ kind: "movie", contentId: "m1" }}
            categories={["video", "audio"]}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    );
    fireEvent.click(screen.getByRole("button", { name: "Audio" }));
    screen.getByRole("dialog", { description: "Details about this title are included." });
    expect(
      (screen.getByRole("button", { name: "Report issue" }) as HTMLButtonElement).disabled,
    ).toBe(true);
    onlineManager.setOnline(true);
    await screen.findByRole("dialog", { description: /to the issue tracker the admins use\.$/ });
  } finally {
    onlineManager.setOnline(true);
  }
});

it("says the report goes to the tracker only for a category the tracker takes", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => trackerStatus(["video"])),
  );
  render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter>
        <ReportProblemDialog
          open
          onOpenChange={() => {}}
          target={{ kind: "movie", contentId: "m1" }}
          categories={["video", "audio"]}
        />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  fireEvent.click(screen.getByRole("button", { name: "Audio" }));
  await screen.findByRole("dialog", {
    description: /Only you and the admins can see your report\.$/,
  });
  fireEvent.click(screen.getByRole("button", { name: "Video" }));
  screen.getByRole("dialog", { description: /to the issue tracker the admins use\.$/ });
});
