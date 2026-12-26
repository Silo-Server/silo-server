// @vitest-environment jsdom
import { GROUP_ACCESS, GROUP_WRITE, serve, allowances } from "./adminTvAccess.test-support";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router";
import { expect, it, vi } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";
import { CardEditingProvider } from "@/pages/admin-users/detail/cardEditing";
import { UnsavedCardGuard } from "@/pages/admin-users/detail/UnsavedCardGuard";

import { reply } from "../adminTv.test-support";
import { SubjectCard } from "./SubjectCard";

it.each(["group", "account"])(
  "blocks navigation during a conflict reload on the %s",
  async (scope) => {
    const { UnsavedChangesGuard } = await vi.importActual<
      typeof import("@/components/UnsavedChangesGuard")
    >("@/components/UnsavedChangesGuard");
    let reads = 0;
    let finish: (() => void) | undefined;
    serve({
      [GROUP_ACCESS]: (options) =>
        reads++ === 0
          ? reply(options, allowances("restricted", [{ kind: "all" }]), { ETag: '"a1"' })
          : new Promise((resolve) => {
              // Another administrator removed the same allowance.
              finish = () =>
                resolve(reply(options, allowances("restricted", []), { ETag: '"a2"' }));
            }),
      [GROUP_WRITE]: () => Promise.reject(v2Problem(412, "precondition_failed", "Changed.")),
    });
    const router = createMemoryRouter([
      {
        path: "/",
        element: (
          <CardEditingProvider>
            {scope === "group" ? <UnsavedChangesGuard /> : <UnsavedCardGuard />}
            <SubjectCard subject={{ kind: "group", groupId: "3" }} />
          </CardEditingProvider>
        ),
      },
      { path: "/away", element: <p>Another page</p> },
    ]);
    render(
      <QueryClientProvider client={new QueryClient()}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );
    fireEvent.click(await screen.findByRole("button", { name: "Remove All channels" }));
    await waitFor(() => expect(finish).toBeDefined());
    await act(() => router.navigate("/away"));
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(screen.getByRole("button", { name: "Save permissions" })).toBeDisabled();
    await act(async () => finish!());
    expect(screen.getByRole("heading", { name: "Live" })).toHaveFocus();
    await act(() => router.navigate("/away"));
    expect(await screen.findByText("Another page")).toBeVisible();
  },
);
