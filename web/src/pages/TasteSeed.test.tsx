import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";
import { toast } from "sonner";
import { afterEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import TasteSeed from "./TasteSeed";

function openPicker() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  setAccessToken("test-session");
  setProfileId("viewer");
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

it("rejects a draft if another tab switched the profile just before Done", async () => {
  const error = vi.spyOn(toast, "error");
  const writes: string[] = [];
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = input instanceof Request ? input.method : init?.method;
    if (method === "POST" || method === "DELETE") {
      writes.push(method);
      return Response.json({ added: 1 });
    }
    return Response.json({ items });
  });
  try {
    openPicker();
    fireEvent.click(await screen.findByText("Quartz"));
    setProfileId("second");
    fireEvent.click(screen.getByRole("button", { name: "Done" }));
    await waitFor(() => expect(error.mock.calls.length + writes.length).toBeGreaterThan(0));
    expect(writes).toEqual([]);
    expect(error).toHaveBeenCalled();
  } finally {
    error.mockRestore();
  }
});
