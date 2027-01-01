// @vitest-environment jsdom
import { page, serve } from "./adminTvAccess.test-support";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";

import { reply } from "../adminTv.test-support";
import { SourcePicker } from "./accessPickers";

it("cannot pick a cached source with Enter after a failed refresh hides its option", async () => {
  const client = new QueryClient();
  const select = vi.fn();
  let reads = 0;
  serve({
    "GET /api/v2/admin/tv/sources": (options) =>
      reads++ === 0
        ? reply(options, page([{ id: "1", name: "Antenna", kind: "tuner" }]))
        : Promise.reject(v2Problem(503, "dependency_unavailable", "Try later.")),
  });
  render(
    <QueryClientProvider client={client}>
      <SourcePicker value={null} onChange={select} />
    </QueryClientProvider>,
  );
  fireEvent.click(screen.getByRole("combobox", { name: "Source" }));
  const option = await screen.findByRole("option", { name: "Antenna" });
  const input = screen.getByRole("combobox", { name: "Search Source" });
  fireEvent.keyDown(input, { key: "ArrowDown" });
  expect(input).toHaveAttribute("aria-activedescendant", option.id);
  await act(() => client.invalidateQueries());
  await screen.findByRole("alert");
  fireEvent.keyDown(input, { key: "Enter" });
  expect(select).not.toHaveBeenCalled();
  expect(input).not.toHaveAttribute("aria-activedescendant");
});
