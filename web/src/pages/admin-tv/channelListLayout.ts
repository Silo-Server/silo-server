/** The layout the admin channel lists share: the Channels page's and a source's. */

// The header and all rows share tracks. On smaller screens source and
// collection links wrap below the station, leaving status and edit in reach.
export const CHANNEL_LIST_CONTAINER = "@container/channels";
/** A list in this layout, without its columns: those are the list's own. */
export const LIST_PANEL =
  "surface-panel divide-border/60 divide-y overflow-hidden rounded-2xl @min-[48rem]/channels:grid @min-[48rem]/channels:gap-x-3";
/** A row: the whole width of the grid, on its columns. */
const SPAN =
  "@min-[48rem]/channels:col-span-full @min-[48rem]/channels:grid @min-[48rem]/channels:grid-cols-subgrid";
// not-sr-only takes the padding and the border sr-only zeroed: they are set again for the table.
export const LIST_HEAD_ROW =
  `sr-only @min-[48rem]/channels:not-sr-only ${SPAN} text-muted-foreground bg-muted/40 text-xs font-medium ` +
  "@min-[48rem]/channels:[padding-block:0.5rem] @min-[48rem]/channels:[border-bottom-width:1px]";
export const LIST_ROW = `grid grid-cols-[minmax(1.25rem,2rem)_minmax(0,1fr)_auto] items-center gap-x-2 gap-y-1 px-3 py-3 hover:bg-surface-hover ${SPAN} @min-[48rem]/channels:gap-y-0 @min-[48rem]/channels:px-0`;
const FIRST = "@min-[48rem]/channels:col-start-2 @min-[48rem]/channels:row-auto";
const IN_TABLE = "@min-[48rem]/channels:col-auto @min-[48rem]/channels:row-auto";
export const LIST_CELL = {
  /** The first column of the header, past the row's own padding. */
  first: FIRST,
  select: `flex col-start-1 row-start-1 ${FIRST}`,
  number: `col-start-1 row-start-2 min-w-0 truncate text-muted-foreground text-xs tabular-nums max-w-28 ${IN_TABLE}`,
  channel: `grid min-w-0 grid-cols-[auto_minmax(0,1fr)] items-center gap-x-2 col-start-2 row-start-1 ${IN_TABLE}`,
  type: `min-w-0 col-start-2 row-start-2 ${IN_TABLE} text-muted-foreground text-xs [overflow-wrap:anywhere]`,
  collections: `flex min-w-0 items-center col-start-2 row-start-4 ${IN_TABLE}`,
  /** A cell with nothing in it takes no line of a row that wraps; a screen reader still has it. */
  none: "@max-[48rem]/channels:sr-only",
  now: `min-w-0 col-start-2 row-start-3 text-xs ${IN_TABLE}`,
  status: `col-start-3 row-start-1 flex flex-col gap-1 items-start text-xs max-w-24 wrap-anywhere ${IN_TABLE}`,
  actions: `flex items-center justify-end col-start-3 row-start-2 row-span-3 ${IN_TABLE}`,
};
