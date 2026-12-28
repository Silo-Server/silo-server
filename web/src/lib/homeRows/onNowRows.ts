import type { TVHomeRow } from "@/api/v2/tvHomeRows";

/** One place on a page: one of its sections, or an On Now row. */
export type PageSlot<S, R = TVHomeRow> =
  | { kind: "section"; section: S }
  | { kind: "onNow"; row: R };

/**
 * Lays On Now rows among a page's sections, as the server places them: each
 * right after the section its `after` names, in the order given. A row whose
 * section is not on this page (the server already moved a row after a section
 * the profile hid; one after a section this client leaves out, or that is
 * gone, has no place here), and a row with none, stands at the top.
 */
export function withOnNowRows<S, R extends { after: string | null } = TVHomeRow>(
  sections: readonly S[],
  idOf: (section: S) => string,
  rows: readonly R[],
): PageSlot<S, R>[] {
  const ids = new Set(sections.map(idOf));
  const top: R[] = [];
  const after = new Map<string, R[]>();
  for (const row of rows) {
    if (row.after && ids.has(row.after)) {
      const list = after.get(row.after) ?? [];
      list.push(row);
      after.set(row.after, list);
    } else {
      top.push(row);
    }
  }
  const out: PageSlot<S, R>[] = top.map((row) => ({ kind: "onNow", row }));
  for (const section of sections) {
    out.push({ kind: "section", section });
    for (const row of after.get(idOf(section)) ?? []) out.push({ kind: "onNow", row });
  }
  return out;
}
