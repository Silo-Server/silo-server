import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderHook, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import { V2ProblemError } from "@/api/v2/request";

import { useMediaRoot } from "./useMediaRoot";

const { folders } = vi.hoisted(() => ({ folders: {} as Record<string, string[]> }));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: async (_operation: string, { query }: { query: { path: string } }) => {
    const names = folders[query.path];
    if (!names) throw new V2ProblemError("browse", { title: "Not found", status: 404 } as never);
    return { items: names.map((name) => ({ name, path: `${query.path}/${name}` })) };
  },
}));

async function find(tree: Record<string, string[]>) {
  Object.keys(folders).forEach((path) => delete folders[path]);
  Object.assign(folders, tree);
  const { result } = renderHook(() => useMediaRoot(), {
    wrapper: ({ children }) => (
      <QueryClientProvider client={new QueryClient()}>{children}</QueryClientProvider>
    ),
  });
  await waitFor(() => expect(result.current.data).toBeDefined());
  return result.current.data;
}

it("looks inside a folder that stands alone, unless it is a library itself", async () => {
  expect(
    await find({ "/mnt/media": ["media"], "/mnt/media/media": ["movies", "television"] }),
  ).toMatchObject({ path: "/mnt/media/media" });
  expect(
    await find({ "/mnt/media": ["Music"], "/mnt/media/Music": ["Genesis", "Rush", "Television"] }),
  ).toMatchObject({ path: "/mnt/media", folders: ["/mnt/media/Music"] });
});
