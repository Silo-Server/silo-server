import { ProblemPagination } from "./problemPagination";
import { RecentProblems, RefusedStarts } from "./ProblemsLists";
import type { AdminInsightsProblems } from "@/hooks/queries/admin/insights";
import { act, renderHook, render } from "@testing-library/react";
import { expect, it } from "vitest";
import { useProblemPage } from "./useProblemPage";

it("resets only the narrowed table before querying", () => {
  const { result, rerender } = renderHook(
    (kind: string) => ({
      problems: useProblemPage(["30d", kind], 25, () => {}),
      refusals: useProblemPage(["30d", "policy"], 10, () => {}),
    }),
    { initialProps: "" },
  );
  act(() => {
    result.current.problems.onPageChange(1, "sessions");
    result.current.refusals.onPageChange(1, "refusals");
  });
  expect(result.current.problems.cursor).toBe("sessions");
  rerender("failed_start");
  expect(result.current.problems.cursor).toBeUndefined();
  expect(result.current.refusals.cursor).toBe("refusals");
  rerender("");
  expect(result.current.problems.cursor).toBeUndefined();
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

it("walks back through the visited cursors and clears history on the first page", () => {
  const { result } = renderHook(() => useProblemPage(["7d"], 10, () => {}));
  act(() => result.current.onPageChange(1, "second"));
  act(() => result.current.onPageChange(2, "third"));
  act(() => result.current.onPageChange(1));
  expect(result.current.cursor).toBe("second");
  act(() => result.current.onPageChange(2, "updated third"));
  expect(result.current.cursor).toBe("updated third");
  act(() => result.current.onPageChange(0));
  expect(result.current.cursor).toBeUndefined();
  expect(result.current.page).toBe(0);
});

it.each([
  { total: 29, before: 7, rowCount: 10, next: "third", range: "8–17 of 29" },
  { total: 9, before: 6, rowCount: 3, next: undefined, range: "7–9 of 9" },
])(
  "shows the current cursor range $range when earlier rows expire",
  ({ total, before, rowCount, next, range }) => {
    const { result } = renderHook(() => useProblemPage(["30d"], 10, () => {}));
    act(() => result.current.onPageChange(1, "second"));
    const { container, getByLabelText } = render(
      <ProblemPagination
        pagination={result.current}
        total={total}
        before={before}
        rowCount={rowCount}
        pageInfo={{ has_more: !!next, next_cursor: next }}
      />,
    );
    expect(container).toHaveTextContent(range);
    expect(getByLabelText("Previous page")).toBeEnabled();
  },
);
