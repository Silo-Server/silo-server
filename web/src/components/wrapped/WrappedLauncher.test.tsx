import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId } from "@/api/client";
import { WrappedLauncher } from "./WrappedLauncher";

vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ profile: { id: "default" } }) }));

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  setAccessToken(null);
  setProfileId(null);
});

it("keeps keyboard navigation inside the recap and closes it when a different account selects the same profile ID", async () => {
  setAccessToken("first");
  setProfileId("default");
  vi.stubGlobal("fetch", async (input: RequestInfo | URL) =>
    Response.json(
      String(input).includes("capabilities")
        ? { state: "available", allowed: true }
        : {
            watch_seconds: 3600,
            active_days: 1,
            months: [3600, ...Array(11).fill(0)],
            movies: 1,
            episodes: 0,
            imports: [],
            first_watched_at: "2025-02-04T17:00:00.000Z",
          },
    ),
  );
  const client = new QueryClient();
  const view = () => (
    <QueryClientProvider client={client}>
      <WrappedLauncher />
    </QueryClientProvider>
  );
  const { rerender } = render(view());
  fireEvent.click(await screen.findByRole("button"));
  await screen.findByRole("button", { name: "Next scene" });
  fireEvent.keyDown(document.activeElement ?? document.body, { key: "ArrowRight" });
  await screen.findByText("First recorded stream on Silo");
  const previous = screen.getByRole("button", { name: "Previous scene" });
  previous.focus();
  fireEvent.click(previous);
  expect(document.activeElement).not.toBe(previous);
  fireEvent.keyDown(document.activeElement ?? document.body, { key: "ArrowRight" });
  await screen.findByText("First recorded stream on Silo");
  const picker = screen.getByRole("combobox");
  picker.focus();
  fireEvent.change(picker, { target: { value: String(new Date().getFullYear() - 1) } });
  await waitFor(() => expect(document.activeElement).toBe(picker));
  setAccessToken("second");
  rerender(view());
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("keeps scene navigation after retry and lets the monthly chart handle its own arrow keys", async () => {
  setAccessToken("first");
  setProfileId("default");
  let fail = true;
  vi.stubGlobal("fetch", async (input: RequestInfo | URL) => {
    if (String(input).includes("capabilities"))
      return Response.json({ state: "available", allowed: true });
    if (fail) return new Response(null, { status: 503 });
    return Response.json({
      watch_seconds: 600,
      active_days: 2,
      months: [200, 0, 400, ...Array(9).fill(0)],
      movies: 0,
      episodes: 0,
      imports: [],
      monthly_winners: [
        { title: "January film", kind: "movie", month: 1, watch_seconds: 100 },
        { title: "March film", kind: "movie", month: 3, watch_seconds: 250 },
      ],
    });
  });
  const client = new QueryClient();
  render(
    <QueryClientProvider client={client}>
      <WrappedLauncher />
    </QueryClientProvider>,
  );
  fireEvent.click(await screen.findByRole("button"));
  const retry = await screen.findByRole("button", { name: /retry/i });
  retry.focus();
  fail = false;
  fireEvent.click(retry);
  await screen.findByRole("button", { name: "Next scene" });
  fireEvent.keyDown(document.activeElement ?? document.body, { key: "ArrowRight" });
  await screen.findByText("March film");
  const march = screen.getByRole("button", { name: /March/ });
  march.focus();
  fireEvent.keyDown(march, { key: "ArrowLeft" });
  expect(document.activeElement).toBe(screen.getByRole("button", { name: /January/ }));
  expect(screen.queryByText("March film")).toBeNull();
  expect(screen.getByText("January film")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Next scene" }));
  expect(screen.queryByText("January film")).toBeNull();
  expect(screen.getByRole("button", { name: "Replay" })).toBeTruthy();
});
