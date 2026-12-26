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
  const picker = screen.getByRole("combobox");
  picker.focus();
  fireEvent.change(picker, { target: { value: String(new Date().getFullYear() - 1) } });
  await waitFor(() => expect(document.activeElement).toBe(picker));
  setAccessToken("second");
  rerender(view());
  expect(screen.queryByRole("dialog")).toBeNull();
});
