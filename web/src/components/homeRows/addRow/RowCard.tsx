import { useId, type ReactNode } from "react";
import { Check, ChevronRight, type LucideIcon } from "lucide-react";
import { useT } from "@/i18n";
import type { PickerCard, RowGroup } from "@/lib/homeRows/catalog";
import { cn } from "@/lib/utils";
import { GROUP_ICONS, GROUP_TINTS, KIND_ICONS } from "../rowIcons";
import { variantSummary } from "@/lib/homeRows/variants";
import { VariantChips } from "./VariantChips";

/**
 * One kind of row in a picker. The whole card is one button; anything under
 * the sentence (variant chips) sits above it as its own buttons, so no button
 * is nested in another.
 */
export function KindCard({
  icon: Icon,
  group,
  label,
  sentence,
  tag,
  compact,
  onPick,
  children,
}: {
  icon: LucideIcon;
  /** Tints the icon tile. */
  group: RowGroup;
  label: string;
  sentence: string;
  /** A checked tag beside the title ("On Home"), and what it says to a screen reader. */
  tag?: { label: string; note: string };
  /** Phones: a chevron instead of whatever goes under the sentence. */
  compact: boolean;
  onPick: () => void;
  children?: ReactNode;
}) {
  const sentenceId = useId();
  return (
    <div
      className={cn(
        "border-border/90 bg-surface/60 hover:bg-accent focus-within:ring-ring/45 focus-within:border-foreground/50 relative grid grid-cols-[2.5rem_minmax(0,1fr)] items-start gap-x-3.5 rounded-[14px] border py-3.5 ps-3.5 pe-4 text-start focus-within:ring-[3px]",
        compact && "pe-10",
      )}
    >
      <span
        aria-hidden
        className={cn(
          "grid size-10 place-items-center rounded-[11px] ring-1 ring-inset",
          GROUP_TINTS[group],
        )}
      >
        <Icon className="size-[19px]" />
      </span>
      <span className="min-w-0">
        {/* The tag sits in the title's line and wraps under it when both don't fit, so
            it never runs into the title or the phone chevron. */}
        <span className="flex flex-wrap items-center justify-between gap-x-2 gap-y-1">
          <button
            type="button"
            aria-describedby={sentenceId}
            onClick={onPick}
            className="flex min-h-5 items-center gap-2 text-start text-[0.90625rem] font-semibold tracking-[-0.01em] outline-none after:absolute after:inset-0 after:rounded-[14px]"
          >
            {label}
          </button>
          {tag ? (
            <span
              aria-hidden
              // A minimum, not a fixed height: Text Size and the browser's font size
              // grow the text and icon, and the tag grows with them.
              className="bg-background/70 ring-border inline-flex min-h-[22px] max-w-full min-w-0 items-center gap-1 rounded-full px-2 py-0.5 text-xs font-semibold ring-1 ring-inset"
            >
              <Check className="text-success size-3 shrink-0" />
              <span className="truncate">{tag.label}</span>
            </span>
          ) : null}
        </span>
        <span
          id={sentenceId}
          // Below the chips or variant summary (/80). Not text-muted-foreground: high
          // contrast pins that brighter than them.
          className="text-foreground/65 mt-0.5 block text-[0.8125rem] leading-[1.45]"
        >
          {sentence}
          {tag ? (
            <>
              {" "}
              <span className="sr-only">{tag.note}</span>
            </>
          ) : null}
        </span>
        {children}
      </span>
      {compact ? (
        <ChevronRight
          aria-hidden
          // The same tone as the description.
          className="text-foreground/65 absolute end-3.5 top-1/2 size-4 -translate-y-1/2"
        />
      ) : null}
    </div>
  );
}

/** One Home row kind in the picker, with its variant chips. */
export function RowCard({
  card,
  onPage,
  pageLabel,
  compact,
  onPick,
}: {
  card: PickerCard;
  /** A row of this kind is already on the page. */
  onPage: boolean;
  pageLabel: string;
  /** Phones: variants as text and a chevron instead of chips. */
  compact: boolean;
  onPick: (presetKey?: string) => void;
}) {
  const t = useT();
  const summary = compact ? variantSummary(card.type) : null;
  return (
    <KindCard
      icon={KIND_ICONS[card.type] ?? GROUP_ICONS[card.group]}
      group={card.group}
      label={card.label}
      sentence={card.sentence}
      tag={
        onPage
          ? {
              label: t("web.home.addRow.onPage", { page: pageLabel }),
              note: t("web.home.addRow.picker.alreadyOn", { page: pageLabel }),
            }
          : undefined
      }
      compact={compact}
      onPick={() => onPick()}
    >
      {summary ? (
        <span className="text-foreground/80 mt-1 block text-[0.8125rem]">{summary}</span>
      ) : compact ? null : (
        <VariantChips card={card} onPick={(presetKey) => onPick(presetKey)} />
      )}
    </KindCard>
  );
}
