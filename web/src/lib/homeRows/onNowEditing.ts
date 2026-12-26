/**
 * On Now rows in the Home rows editors. They are not sections: they are read
 * and written through their own routes, and the editors list them among the
 * sections, each right after the section it stands after. These helpers are
 * that list's arithmetic.
 */
import type { AdminTVHomeRow, TVHomeRow, TVHomeRowWrite } from "@/api/v2/tvHomeRows";
import { TV_ON_NOW_TYPE } from "@/lib/sectionTypes";
import { onNowSourceOf, type OnNowSource } from "./onNowSource";
import { withOnNowRows } from "./onNowRows";
import type { RowDraft } from "./rowDraft";
import type { HomeRow } from "./types";

/** An editor's id for an On Now row, apart from every section id. */
const ID_PREFIX = "on-now:";

/** One On Now row as an editor holds it. */
export interface OnNowEditRow {
  /** The server's id; absent for a row not saved yet. */
  id?: string;
  /** The editor's id for the row: its server id, or a made-up one until it is saved. */
  key: string;
  title: string;
  source: OnNowSource;
  itemLimit: number;
  /** The section the row stands right after; null for the top. */
  after: string | null;
  /** The profile added it (always false on the admin surface). */
  own: boolean;
  /** Admin: the row is enabled. Profile: the profile has not hidden it. */
  shown: boolean;
  /** False for a row of the profile's own whose channels it is not shown now. */
  available: boolean;
}

export function onNowRowId(row: OnNowEditRow): string {
  return ID_PREFIX + row.key;
}

export function isOnNowRowId(id: string): boolean {
  return id.startsWith(ID_PREFIX);
}

/** The editor row for an On Now row. */
export function onNowHomeRow(row: OnNowEditRow): HomeRow {
  return {
    id: onNowRowId(row),
    title: row.title,
    sectionType: TV_ON_NOW_TYPE,
    config: { ...row.source },
    itemLimit: row.itemLimit,
    hero: false,
    shown: row.shown,
    own: row.own,
    ...(row.available ? {} : { unavailable: true }),
  };
}

/** The editor's sections with the On Now rows among them. */
export function withOnNowEditRows(
  sections: readonly HomeRow[],
  rows: readonly OnNowEditRow[],
): HomeRow[] {
  return withOnNowRows(sections, (section) => section.id, rows).map((slot) =>
    slot.kind === "section" ? slot.section : onNowHomeRow(slot.row),
  );
}

/**
 * The On Now rows as the list now orders them: in that order, each after the
 * nearest section above it (the top when none is). What the editor shows
 * after a move is what is saved. Null when that changes nothing.
 */
export function placeOnNowRows(
  orderedIds: readonly string[],
  rows: readonly OnNowEditRow[],
): OnNowEditRow[] | null {
  const byId = new Map(rows.map((row) => [onNowRowId(row), row]));
  const placed: OnNowEditRow[] = [];
  let section: string | null = null;
  for (const id of orderedIds) {
    const row = byId.get(id);
    if (!row) {
      section = id;
      continue;
    }
    placed.push(row.after === section ? row : { ...row, after: section });
    byId.delete(id);
  }
  // A row the order left out keeps its place at the end of its section's rows.
  placed.push(...byId.values());
  // Rows after different sections stand in their sections' order whatever
  // their own, so only a new section or a new order after one is a change.
  return placesOf(placed) === placesOf(rows) ? null : placed;
}

/** Each row's section and its place among that section's rows. */
function placesOf(rows: readonly OnNowEditRow[]): string {
  const bySection = new Map<string | null, string[]>();
  for (const row of rows) bySection.set(row.after, [...(bySection.get(row.after) ?? []), row.key]);
  return JSON.stringify([...bySection].sort(([a], [b]) => String(a).localeCompare(String(b))));
}

/** A row from the add or edit form, over `row` when it edits one. */
export function onNowRowFromDraft(
  draft: RowDraft,
  row: Omit<OnNowEditRow, "title" | "source" | "itemLimit">,
): OnNowEditRow {
  return {
    ...row,
    title: draft.title.trim(),
    source: onNowSourceOf(draft.config),
    itemLimit: draft.itemLimit,
  };
}

export function fromProfileRow(row: TVHomeRow): OnNowEditRow {
  return {
    id: row.id,
    key: row.id,
    title: row.title,
    source: onNowSourceOf(row),
    itemLimit: row.item_limit,
    after: row.after,
    own: row.own,
    shown: !row.hidden,
    available: row.available,
  };
}

export function fromAdminRow(row: AdminTVHomeRow, index: number): OnNowEditRow {
  return {
    id: row.id,
    key: row.id ?? `unsaved-${index}`,
    title: row.title,
    source: onNowSourceOf(row),
    itemLimit: row.item_limit,
    after: row.after,
    own: false,
    shown: row.enabled,
    available: true,
  };
}

/** A profile's write: its own rows whole, and where it put the administrator's and whether it hid them. */
export function toProfileWrite(row: OnNowEditRow): TVHomeRowWrite {
  if (!row.own) return { id: row.id, own: false, after: row.after, hidden: !row.shown };
  return {
    ...(row.id ? { id: row.id } : {}),
    own: true,
    title: row.title,
    ...row.source,
    item_limit: row.itemLimit,
    after: row.after,
    hidden: !row.shown,
  };
}

export function toAdminWrite(row: OnNowEditRow): AdminTVHomeRow {
  return {
    ...(row.id ? { id: row.id } : {}),
    title: row.title,
    ...row.source,
    item_limit: row.itemLimit,
    after: row.after,
    enabled: row.shown,
  };
}
