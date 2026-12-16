// Shared metadata workspace controls: per-slot lock toggle, stale-data refresh
// notice, and clamped bidirectional overview text.
import { Lock, Unlock } from "lucide-react";
import type { ItemDetail } from "@/api/types";
import { useItemLockListWritePending, useUpdateItemMetadata } from "@/hooks/queries/items";
import { useClampCut } from "@/hooks/useClampCut";
import { toggleLockedField } from "@/components/EditMetadataDialog.form";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";

// One image's lock toggle. A save sends the whole lock list, so no toggle
// starts while another write to the row, from here or its editor, is still
// settling: two quick toggles would drop one lock.
export function SlotLockToggle({
  owner,
  field,
  inheritedLock,
  label,
  lockedHint,
  unlockedHint,
  iconOnly = false,
  className,
  stateClassName,
}: {
  owner: ItemDetail | undefined;
  field: number;
  /** Locked by the series' or title's Images lock, changed elsewhere. */
  inheritedLock: boolean;
  label: string;
  lockedHint: string;
  unlockedHint: string;
  /** Shows the icon without the "Locked" text inside compact rail rows. */
  iconOnly?: boolean;
  className?: string;
  stateClassName: (locked: boolean) => string;
}) {
  const t = useT();
  const update = useUpdateItemMetadata(owner?.content_id ?? "");
  const writing = useItemLockListWritePending(owner?.content_id ?? "");
  const ownLock = owner?.locked_fields?.includes(field) ?? false;
  const locked = ownLock || inheritedLock;
  return (
    <button
      type="button"
      disabled={!owner || inheritedLock || writing}
      aria-pressed={locked}
      aria-label={label}
      title={
        inheritedLock
          ? t("web.admin.metadata.lock.inheritedHint")
          : locked
            ? lockedHint
            : unlockedHint
      }
      onClick={() =>
        owner &&
        update.mutate({ locked_fields: toggleLockedField(owner.locked_fields, field, !ownLock) })
      }
      className={cn(
        "focus-visible:ring-ring/50 inline-flex min-h-6 min-w-6 items-center justify-center gap-1 rounded-md px-1.5 text-[0.625rem] font-medium outline-none focus-visible:ring-[3px] disabled:cursor-not-allowed",
        className,
        stateClassName(locked),
      )}
    >
      {locked ? <Lock className="size-3" aria-hidden /> : <Unlock className="size-3" aria-hidden />}
      {locked && !iconOnly ? t("web.admin.metadata.lock.locked") : null}
    </button>
  );
}

export function RefreshErrorNotice({
  isFetching,
  onRetry,
  className,
}: {
  isFetching: boolean;
  onRetry: () => void;
  className?: string;
}) {
  const t = useT();
  return (
    <div
      role="alert"
      className={cn(
        "border-destructive/30 bg-destructive/10 text-destructive-label flex flex-wrap items-center justify-between gap-2 rounded-lg border px-3 py-1.5 text-xs",
        className,
      )}
    >
      <span>{t("web.admin.metadata.loadFailed")}</span>
      <Button
        size="sm"
        variant="outline"
        disabled={isFetching}
        onClick={onRetry}
        className="h-6 px-2 text-xs"
      >
        {t("web.admin.metadata.retry")}
      </Button>
    </div>
  );
}

export function ClampedBidiParagraph({ text, className }: { text: string; className?: string }) {
  const ref = useClampCut<HTMLParagraphElement>(text);
  return (
    <p ref={ref} dir="auto" className={cn("bidi-text line-clamp-2", className)}>
      {text}
    </p>
  );
}
