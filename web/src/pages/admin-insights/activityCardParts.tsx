import type { ReactNode } from "react";

import { useT } from "@/i18n";
import {
  activityMethodMeta,
  decisionBadgeClass,
  formatDecisionLabel,
} from "@/pages/adminActivityPresentation";

/*
 * The pieces a stream's card and its details share on Activity, for a library
 * session and a live one alike, so the two read the same.
 */

/**
 * Links inside a row that itself toggles details, underlined on hover like the
 * other admin tables while the row's highlight steps back (ROW_HOVER_CLASS).
 * The default theme's primary matches its foreground, so the color alone
 * shows nothing there.
 */
export const ROW_LINK_CLASS =
  "rounded-sm decoration-1 underline-offset-3 transition-colors hover:text-primary hover:underline active:underline focus-visible:text-primary focus-visible:underline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring";

/**
 * A row link's text, truncated with "…" inside the link. The link itself can't
 * truncate: Firefox and WebKit clip its text to its rounded corners with either
 * `overflow: hidden` or `overflow-x: clip`, which cuts off a first or last
 * letter's descender (the "j" in "jordan"). This box has no corners, and the
 * link keeps its rounded focus ring. It clips only the inline axis: `truncate`'s
 * `overflow: hidden` would cut the top of "Ẩ" and Arabic vowel marks below the
 * line. Padding offset by a negative margin, as in `OVERFLOW_CLIP`, moves the clip
 * past the text's edges, so ink that reaches beyond them (the hook of a leading
 * "j") stays whole. The box takes no pointer events, so its padding can't catch
 * a click meant for a neighbouring link or the row; the link's own box still
 * does. A flex-item link needs `min-w-0` to shrink; a block link needs
 * `flow-root`, or the negative margins pass through it and stretch its focus
 * ring.
 */
export function RowLinkText({
  children,
  className = "",
}: {
  children: ReactNode;
  className?: string;
}) {
  return (
    <span
      className={`pointer-events-none -m-[0.25em] block overflow-x-clip p-[0.25em] text-ellipsis whitespace-nowrap ${className}`}
    >
      {children}
    </span>
  );
}

/** The chevron button that shows a row's or card's details. */
export const DETAILS_BUTTON_CLASS =
  "text-muted-foreground hover:text-foreground hover:bg-surface-raised flex h-7 w-7 shrink-0 items-center justify-center rounded-md transition-colors";

export function ActivityMethodBadge({ method }: { method: string }) {
  const t = useT();
  const meta = activityMethodMeta(method);
  return (
    <span
      aria-label={t("web.admin.activity.row.methodBadge", { method: meta.label })}
      title={meta.description}
      className={`inline-flex max-w-full min-w-0 shrink-0 rounded border px-1.5 py-0.5 text-[0.625rem] leading-snug font-semibold ${meta.badgeClass}`}
    >
      <span className="truncate">{meta.label}</span>
    </span>
  );
}

// The decision list and the stream table share one label column, so they line
// up; the client and session lists sit in narrower columns beside them.
export const FACT_LIST_CLASS =
  "grid grid-cols-[6rem_1fr] gap-y-1 sm:grid-cols-[9rem_1fr] [&>dt]:pe-3";
export const SIDE_FACT_LIST_CLASS =
  "grid grid-cols-[6rem_1fr] gap-y-1 sm:grid-cols-[7rem_1fr] [&>dt]:pe-3";
export const PANEL_HEADING_CLASS = "text-muted-foreground mb-1.5 text-[0.6875rem] font-medium";

export function StreamDetailRow({
  label,
  decision,
  source,
  delivered,
  tags,
}: {
  label: string;
  /** Absent for a row that compares values rather than a stream the route handles. */
  decision?: string;
  source: string;
  delivered: string;
  tags: (string | null | undefined)[];
}) {
  return (
    <tr>
      <th scope="row" className="py-0.5 pe-3 text-start font-normal">
        <span className="inline-flex items-center gap-1.5">
          <span>{label}</span>
          {decision ? (
            <span
              className={`inline-flex rounded border px-1 py-0.5 text-[0.625rem] leading-none font-semibold ${decisionBadgeClass(decision)}`}
            >
              {formatDecisionLabel(decision)}
            </span>
          ) : null}
        </span>
      </th>
      <td className="text-muted-foreground py-0.5 pe-3 break-words">{source}</td>
      <td className="py-0.5 break-words">
        {delivered}
        {tags.filter(Boolean).map((tag) => (
          <span
            key={tag}
            className="border-border text-muted-foreground ms-1.5 inline-block rounded border px-1 text-[0.625rem] leading-4"
          >
            {tag}
          </span>
        ))}
      </td>
    </tr>
  );
}
