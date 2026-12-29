import { StrictMode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, onTestFinished, vi } from "vitest";
import {
  captureProfileRequestContext,
  refreshAuthentication,
  setAccessToken,
  setProfileId,
  setProfileToken,
  setRefreshToken,
  StaleApiRequestContextError,
} from "@/api/client";
import { SeasonalWrapped } from "./SeasonalWrapped";
import { invitationRequest } from "./wrappedAccess";
import { wrappedSeason } from "./wrappedSeason";

vi.mock("@/hooks/useAuth", () => ({
  useOptionalAuth: () => ({ profile: { id: "default" } }),
  useAuth: () => ({ profile: { id: "default" } }),
}));

function startSession(now = new Date(2026, 11, 20, 12)) {
  vi.useFakeTimers({ toFake: ["Date"] });
  vi.setSystemTime(now);
  setAccessToken("first");
  setRefreshToken("initial-refresh");
  setProfileId("default");
}

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  setAccessToken(null);
  setRefreshToken(null);
  setProfileId(null);
});

it("uses the same recap across New Year and includes exactly 15 local dates on each side", () => {
  expect(wrappedSeason(new Date(2028, 11, 16, 23, 59, 59))).toBeNull();
  expect(wrappedSeason(new Date(2028, 11, 17))).toBe(2028);
  expect(wrappedSeason(new Date(2029, 0, 1))).toBe(2028);
  expect(wrappedSeason(new Date(2029, 0, 16, 23, 59, 59))).toBe(2028);
  expect(wrappedSeason(new Date(2029, 0, 17))).toBeNull();
});

it("rejects a replaced profile proof and never retries a refused claim", async () => {
  startSession();
  const send = vi.fn(async () => Response.json({}, { status: 401 }));
  vi.stubGlobal("fetch", send);
  const stale = captureProfileRequestContext()!;
  setProfileToken(null);
  await expect(invitationRequest(stale, false, 2026, "claim")).rejects.toBeInstanceOf(
    StaleApiRequestContextError,
  );
  expect(send).not.toHaveBeenCalled();
  await expect(
    invitationRequest(captureProfileRequestContext()!, false, 2026, "claim"),
  ).rejects.toMatchObject({ status: 401 });
  expect(send).toHaveBeenCalledTimes(1);
});

it("uses the rotated access token while the same profile is active", async () => {
  startSession();
  const credentials: (string | null)[] = [];
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    if (String(input).includes("/auth/refresh"))
      return Response.json({ access_token: "second", refresh_token: "next-refresh" });
    credentials.push(new Headers(init?.headers).get("Authorization"));
    return Response.json({ state: "hidden" });
  });
  const context = captureProfileRequestContext()!;
  expect(await refreshAuthentication()).toBe(true);
  await invitationRequest(context, false, 2026, "dismiss");
  expect(credentials).toEqual(["Bearer second"]);
});

it("claims once after onboarding and waits for Watch to fetch the previous year in January", async () => {
  startSession(new Date(2027, 0, 10, 12));
  const actions: string[] = [];
  const reports: string[] = [];
  const client = new QueryClient();
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), location.href);
    if (url.pathname.endsWith("/onboarding/state"))
      return Response.json({ state: { done: false } }, { headers: { ETag: '"initial"' } });
    if (url.pathname.endsWith("/capabilities"))
      return Response.json({ state: "available", allowed: true, invitations: true });
    if (url.pathname.endsWith("/invitation")) {
      const body = JSON.parse(String(init?.body));
      actions.push(body.action + "-" + body.year);
      return Response.json({ state: body.action === "claim" ? "prompt" : "hidden" });
    }
    reports.push(url.searchParams.get("year") ?? "");
    return Response.json({
      watch_seconds: 30,
      active_days: 1,
      months: [30, ...Array(11).fill(0)],
      movies: 1,
      episodes: 0,
      imports: [],
    });
  });
  render(
    <StrictMode>
      <QueryClientProvider client={client}>
        <SeasonalWrapped ready />
      </QueryClientProvider>
    </StrictMode>,
  );
  await waitFor(() =>
    expect(
      client.getQueryCache().find({ queryKey: ["onboarding"], exact: false })?.state.status,
    ).toBe("success"),
  );
  expect(actions).toEqual([]);
  client.setQueriesData({ queryKey: ["onboarding"] }, { done: true });
  const watch = await screen.findByRole("button", { name: "Watch my Wrapped" });
  expect(actions).toEqual(["claim-2026"]);
  expect(reports).toEqual([]);
  fireEvent.click(watch);
  await screen.findByRole("button", { name: "Next scene" });
  expect(new Set(reports)).toEqual(new Set(["2026"]));
  fireEvent.click(screen.getByRole("button", { name: "Close" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(screen.queryByRole("button", { name: "Watch my Wrapped" })).toBeNull();
  expect(actions).toEqual(["claim-2026"]);
});

it.each(["during the claim", "while the prompt is open"])(
  "keeps the only prompt when Home reloads %s",
  async (moment) => {
    startSession();
    const client = new QueryClient();
    let answer = () => {};
    const claim = vi.fn(async () => {
      if (claim.mock.calls.length > 1) return Response.json({ state: "hidden" });
      await new Promise<void>((resolve) => (answer = resolve));
      return Response.json({ state: "prompt" });
    });
    vi.stubGlobal("fetch", claim);
    const admin = {
      title: (year: string) => year,
      description: "",
      watch: "Watch",
      storyTitle: "",
    };
    const view = (ready: boolean) => (
      <QueryClientProvider client={client}>
        <SeasonalWrapped ready={ready} admin={admin} />
      </QueryClientProvider>
    );
    const { rerender } = render(view(true));
    await waitFor(() => expect(claim).toHaveBeenCalledTimes(1));
    const reload = () => {
      rerender(view(false));
      rerender(view(true));
    };
    if (moment === "during the claim") reload();
    answer();
    const dialog = await screen.findByRole("dialog");
    if (moment === "while the prompt is open") reload();
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.getByRole("dialog")).toBeTruthy();
    if (moment === "while the prompt is open") expect(screen.getByRole("dialog")).toBe(dialog);
    expect(claim).toHaveBeenCalledTimes(1);
  },
);

it.each(["Maybe later", "Close"])("leaves nothing on the page after %s", async (name) => {
  startSession();
  const send = vi.fn(async () => Response.json({ state: "prompt" }));
  vi.stubGlobal("fetch", send);
  render(
    <QueryClientProvider client={new QueryClient()}>
      <SeasonalWrapped
        ready
        admin={{
          title: (year) => year,
          description: "Server",
          watch: "Watch",
          storyTitle: "Story",
        }}
      />
    </QueryClientProvider>,
  );
  fireEvent.click(await screen.findByRole("button", { name }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(screen.queryByRole("button")).toBeNull();
  expect(send).toHaveBeenCalledTimes(1);
});

it.each(["another dialog", "a hidden tab"])(
  "defers an awarded prompt when interrupted by %s during the claim",
  async (interruption) => {
    startSession();
    const client = new QueryClient();
    const hidden = vi.spyOn(document, "hidden", "get").mockReturnValue(false);
    const other = document.createElement("dialog");
    onTestFinished(() => other.remove());
    const claim = vi.fn(async () => {
      if (interruption === "another dialog") {
        other.open = true;
        document.body.append(other);
      } else {
        hidden.mockReturnValue(true);
        fireEvent(document, new Event("visibilitychange"));
      }
      return Response.json({ state: "prompt" });
    });
    vi.stubGlobal("fetch", claim);
    render(
      <StrictMode>
        <QueryClientProvider client={client}>
          <SeasonalWrapped
            ready
            admin={{
              title: (year) => year,
              description: "Server",
              watch: "Watch",
              storyTitle: "Story",
            }}
          />
        </QueryClientProvider>
      </StrictMode>,
    );
    await waitFor(() =>
      expect(
        client.getQueryCache().find({ queryKey: ["wrapped-invitation"], exact: false })?.state
          .status,
      ).toBe("success"),
    );
    expect(screen.queryByRole("button", { name: "Maybe later" })).toBeNull();
    if (interruption === "another dialog") other.open = false;
    else {
      hidden.mockReturnValue(false);
      fireEvent(document, new Event("visibilitychange"));
    }
    await screen.findByRole("button", { name: "Maybe later" });
    expect(claim).toHaveBeenCalledTimes(1);
  },
);
