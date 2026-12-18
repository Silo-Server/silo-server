import { RecentProblems, RefusedStarts } from "./ProblemsLists";
import type { AdminInsightsProblems } from "@/hooks/queries/admin/insights";
import { act, renderHook, render } from "@testing-library/react";
import { expect, it } from "vitest";
import { useProblemPage } from "./useProblemPage";
import { ProblemPagination } from "./problemPagination";

it("resets only the narrowed table before querying and keeps its chosen page size", () => {
  const { result, rerender } = renderHook(
    (kind: string) => ({
      problems: useProblemPage(["30d", kind], 25, () => {}),
      refusals: useProblemPage(["30d", "policy"], 10, () => {}),
    }),
    { initialProps: "" },
  );
  act(() => {
    result.current.problems.onPageChange(3);
    result.current.refusals.onPageChange(2);
  });
  expect(result.current.problems.offset).toBe(75);
  rerender("failed_start");
  expect(result.current.problems).toMatchObject({ offset: 0, pageSize: 25 });
  expect(result.current.refusals.offset).toBe(20);
  rerender("");
  expect(result.current.problems.offset).toBe(0);
});
it("returns to the last available page if rolling data shrinks after refresh", () => {
  const { result } = renderHook(() => useProblemPage(["7d"], 10, () => {}));
  act(() => result.current.onPageChange(3));
  render(<ProblemPagination pagination={result.current} total={21} />);
  expect(result.current.offset).toBe(20);
});

it("renders new server problem and refusal kinds by their raw codes", () => {
  const rows = JSON.parse(
    '{"problems":[{"kind":"stalled_audio","session_id":"a","title":"A","client_name":"Player"}],"refusals":[{"kind":"device_limit","title":"B","reason":"policy_denied","count":1,"client_name":"Player"}]}',
  ) as AdminInsightsProblems;
  const { getByText } = render(
    <>
      <RecentProblems
        problems={rows.problems}
        controls={null}
        pagination={null}
        emptyText=""
        onOpen={() => {}}
      />
      <RefusedStarts refusals={rows.refusals} controls={null} pagination={null} />
    </>,
  );
  expect(getByText("stalled_audio")).toBeTruthy();
  expect(getByText("device_limit")).toBeTruthy();
});

it("retains the report cutoff only on later pages of the same scope", () => {
  const { result, rerender } = renderHook(
    (range: string) => useProblemPage([range], 10, () => {}),
    {
      initialProps: "7d",
    },
  );
  const cutoff = "2026-03-30T20:16:14.564Z";
  act(() => result.current.onPageChange(1, cutoff));
  expect(result.current.asOf).toBe(cutoff);
  act(() => result.current.onPageChange(0, cutoff));
  expect(result.current.asOf).toBeUndefined();
  act(() => result.current.onPageChange(2, cutoff));
  rerender("30d");
  expect(result.current.asOf).toBeUndefined();
});
