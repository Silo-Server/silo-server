import { useState, type ReactNode } from "react";
import { TriangleAlert } from "lucide-react";

import type { AdminTvCollection, AdminTvWarning } from "@/api/v2/adminTv";
import { useT, type MessageKey } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatCount } from "@/lib/numberFormat";

const WARNING_TEXT: Record<AdminTvWarning, MessageKey> = {
  selector_matches_nothing: "web.admin.tv.warning.selectorMatchesNothing",
  selector_truncated: "web.admin.tv.warning.selectorTruncated",
  schedule_capped: "web.admin.tv.warning.scheduleCapped",
  on_air_kept: "web.admin.tv.warning.onAirKept",
  schedule_not_built: "web.admin.tv.warning.scheduleNotBuilt",
};

/** What a write found about a channel's timeline, in plain words. */
export function TvWarnings({ warnings }: { warnings: readonly AdminTvWarning[] }) {
  const t = useT();
  if (warnings.length === 0) return null;
  return (
    <div
      role="status"
      className="border-warning/40 bg-warning/10 flex items-start gap-2.5 rounded-xl border p-3 text-sm"
    >
      <TriangleAlert className="text-warning mt-0.5 size-4 shrink-0" aria-hidden="true" />
      <ul className="min-w-0 space-y-1">
        {warnings.map((warning) => (
          <li key={warning}>{t(WARNING_TEXT[warning])}</li>
        ))}
      </ul>
    </div>
  );
}

/** What a reload after a conflict did, with every field already named for display. */
export interface ReloadOutcome {
  /** Fields the admin had left alone that now show the other admin's value. */
  updated: string[];
  /** Fields that still hold the admin's unsaved edit. */
  kept: string[];
  /** The kept fields the other admin changed too. */
  overwrites: string[];
}

/** Says what a reload after a conflict changed on screen and what saving will do. */
export function ReloadNotice({ outcome }: { outcome: ReloadOutcome | null }) {
  const t = useT();
  if (!outcome) return null;
  const { updated, kept, overwrites } = outcome;
  return (
    <div role="status" className="surface-panel-subtle space-y-1 rounded-xl p-3 text-sm">
      <p>
        {updated.length > 0
          ? t("web.admin.tv.conflict.reloaded.updated", { fields: joinList(updated) })
          : t("web.admin.tv.conflict.reloaded.nothingUpdated")}
      </p>
      {kept.length > 0 ? (
        <p>{t("web.admin.tv.conflict.reloaded.kept", { fields: joinList(kept) })}</p>
      ) : null}
      {overwrites.length > 0 ? (
        <p className="text-warning">
          {t("web.admin.tv.conflict.reloaded.overwrites", { fields: joinList(overwrites) })}
        </p>
      ) : null}
    </div>
  );
}

/** The server's refusal of one field, shown under it; `id` is what the input is described by. */
export function TvFieldError({ id, children }: { id: string; children?: string }) {
  if (!children) return null;
  return (
    <p id={id} role="alert" className="text-destructive text-xs wrap-anywhere">
      {children}
    </p>
  );
}

/**
 * A failed write in words: the server's summary, then each refusal the form
 * has no field for. `placed` lists the field keys the form shows itself.
 */
export function TvWriteError({
  error,
  fieldErrors = {},
  placed = [],
}: {
  error: string;
  fieldErrors?: Record<string, string>;
  placed?: readonly string[];
}) {
  if (!error) return null;
  const unplaced = Object.entries(fieldErrors).filter(([key]) => !placed.includes(key));
  // Every refusal is said at its own field: saying it here too reads it twice.
  if (unplaced.length === 0 && Object.keys(fieldErrors).length > 0) return null;
  return (
    <div role="alert" className="text-destructive space-y-1 text-sm">
      <p>{error}</p>
      {unplaced.length > 0 ? (
        <ul className="list-disc ps-5">
          {unplaced.map(([key, detail]) => (
            <li key={key}>
              <code className="text-xs">{key}</code> {detail}
            </li>
          ))}
        </ul>
      ) : null}
    </div>
  );
}

/**
 * A section that can hold a refused field: a refusal opens it, and nothing but
 * the admin closes it, so it stays open while the field is corrected.
 */
export function RefusableSection({
  refused,
  className,
  children,
}: {
  /** Whether a field in it is refused now. */
  refused: boolean;
  className?: string;
  /** Its `summary`, then what it holds. */
  children: ReactNode;
}) {
  const [open, setOpen] = useState(refused);
  const [seen, setSeen] = useState(refused);
  if (refused !== seen) {
    setSeen(refused);
    if (refused) setOpen(true);
  }
  return (
    <details
      className={className}
      open={open}
      onToggle={(event) => setOpen(event.currentTarget.open)}
    >
      {children}
    </details>
  );
}

/**
 * What a collection says of the source groups it keeps in sync: which, or how
 * many, and a warning once a source no longer lists one.
 */
export function LinkedFact({ groups }: { groups: AdminTvCollection["groups"] }) {
  const t = useT();
  const missing = groups.find((group) => group.state !== "following");
  if (missing)
    return (
      <span className="border-destructive/40 text-destructive rounded-md border px-2 py-0.5 text-xs">
        {missing.state === "group_missing"
          ? t("web.admin.tv.collections.card.groupMissing")
          : t("web.admin.tv.collections.card.sourceMissing")}
      </span>
    );
  const [first] = groups;
  if (!first) return null;
  return (
    <span
      dir="auto"
      className="border-border text-muted-foreground rounded-md border px-2 py-0.5 text-xs"
    >
      {groups.length === 1
        ? t("web.admin.tv.collections.card.syncedGroup", { group: first.group })
        : t("web.admin.tv.collections.card.syncedGroups", {
            count: groups.length,
            count_text: formatCount(groups.length),
          })}
    </span>
  );
}
