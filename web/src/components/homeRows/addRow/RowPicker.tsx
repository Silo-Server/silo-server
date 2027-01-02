import { useCallback, useEffect, useId, useRef, useState } from "react";
import { useStepDialogScroll } from "@/components/calm/stepDialogScroll";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";
import type { PickerCard, PickerGroup, RowGroup } from "@/lib/homeRows/catalog";
import { cn } from "@/lib/utils";
import { PickerRail } from "./PickerRail";
import { groupPanelId, groupTabId } from "./pickerIds";
import { RowCard } from "./RowCard";
import { motionScrollBehavior } from "@/hooks/usePrefersReducedMotion";

/** Ignore scroll-spy updates this long after a tab click starts a smooth scroll. */
const TAB_SCROLL_LOCK_MS = 700;

/**
 * Step 1: every kind of row, grouped, with a rail of groups that scrolls the
 * list. Picking a card (or one of its variant chips) moves on to step 2.
 */
export function RowPicker({
  groups,
  query,
  onClearSearch,
  pageLabel,
  typesOnPage,
  narrow,
  onPick,
}: {
  groups: PickerGroup[];
  query: string;
  onClearSearch: () => void;
  pageLabel: string;
  typesOnPage: ReadonlySet<string>;
  /** Below 64rem: chip rail on top, one column, variants as text. */
  narrow: boolean;
  onPick: (card: PickerCard, presetKey?: string) => void;
}) {
  const t = useT();
  const baseId = useId();
  const pane = useRef<HTMLDivElement>(null);
  const [railEl, setRailEl] = useState<HTMLDivElement | null>(null);
  const { scrollHeader, scroller, setScrollPaddingTop } = useStepDialogScroll();
  const [selected, setSelected] = useState<RowGroup | undefined>();
  const lockedUntil = useRef(0);
  const active = groups.some((group) => group.group === selected) ? selected : groups[0]?.group;

  // Keep keyboard focus (e.g. Shift+Tab up the list) clear of the sticky chip
  // bar while the dialog header scrolls with the body.
  useEffect(() => {
    if (!scrollHeader || !narrow || !railEl) {
      setScrollPaddingTop(null);
      return;
    }
    const syncPadding = () => {
      setScrollPaddingTop(railEl.offsetHeight + 12);
    };
    syncPadding();
    if (typeof ResizeObserver === "undefined") {
      return () => setScrollPaddingTop(null);
    }
    const observer = new ResizeObserver(syncPadding);
    observer.observe(railEl);
    return () => {
      observer.disconnect();
      setScrollPaddingTop(null);
    };
  }, [scrollHeader, narrow, railEl, setScrollPaddingTop]);

  function selectGroup(group: RowGroup) {
    setSelected(group);
    lockedUntil.current = Date.now() + TAB_SCROLL_LOCK_MS;
    const section = document.getElementById(groupPanelId(baseId, group));
    if (!section) return;
    const container = scrollHeader ? scroller : pane.current;
    if (container && typeof container.scrollTo === "function") {
      const stickyOffset = scrollHeader && narrow ? (railEl?.offsetHeight ?? 0) : 0;
      const topPadding = narrow ? 12 : 16;
      const delta =
        section.getBoundingClientRect().top -
        container.getBoundingClientRect().top -
        stickyOffset -
        topPadding;
      container.scrollTo({
        top: Math.max(0, container.scrollTop + delta),
        behavior: motionScrollBehavior(),
      });
      return;
    }
    section.scrollIntoView?.({ block: "start", behavior: motionScrollBehavior() });
  }

  const followScroll = useCallback(() => {
    const container = scrollHeader ? scroller : pane.current;
    if (!container || Date.now() < lockedUntil.current) return;
    const stickyOffset = scrollHeader && narrow ? (railEl?.offsetHeight ?? 0) : 0;
    const top = container.getBoundingClientRect().top + stickyOffset;
    let current = groups[0]?.group;
    for (const group of groups) {
      const section = document.getElementById(groupPanelId(baseId, group.group));
      if (section && section.getBoundingClientRect().top - top <= 24) current = group.group;
    }
    if (current !== active) setSelected(current);
  }, [active, baseId, groups, narrow, railEl, scrollHeader, scroller]);

  useEffect(() => {
    if (!scrollHeader || !scroller) return;
    scroller.addEventListener("scroll", followScroll, { passive: true });
    return () => scroller.removeEventListener("scroll", followScroll);
  }, [scrollHeader, scroller, followScroll]);

  if (groups.length === 0) {
    return (
      <div className="grid place-items-center gap-3 px-6 py-16 text-center">
        <p className="text-muted-foreground text-sm" role="status">
          {t("web.home.addRow.picker.noMatch", { query })}
        </p>
        <Button type="button" variant="outline" size="sm" onClick={onClearSearch}>
          {t("web.home.addRow.picker.clearSearch")}
        </Button>
      </div>
    );
  }

  return (
    <div
      className={cn(
        "grid min-h-0 flex-1",
        narrow
          ? "grid-cols-[minmax(0,1fr)] grid-rows-[auto_minmax(0,1fr)] gap-3"
          : "grid-cols-[min(14.5rem,35%)_minmax(0,1fr)]",
      )}
    >
      <div
        ref={setRailEl}
        className={cn(
          narrow
            ? cn(
                "pt-3",
                scrollHeader && "bg-background border-border sticky top-0 z-10 border-b pb-2",
              )
            : cn(
                "border-border overflow-y-auto border-e px-3 py-4",
                scrollHeader && "sticky top-0 max-h-[var(--step-dialog-scroll-h,100%)] self-start",
              ),
        )}
      >
        <PickerRail
          baseId={baseId}
          groups={groups}
          active={active}
          onSelect={selectGroup}
          orientation={narrow ? "horizontal" : "vertical"}
        />
        {narrow ? null : (
          <p className="border-border text-muted-foreground mx-1 mt-3.5 border-t px-2 pt-3.5 text-[0.8125rem] leading-[1.55]">
            {t("web.home.addRow.picker.onPageNote", {
              page: pageLabel,
              b: (chunks) => <b className="text-foreground font-medium">{chunks}</b>,
            })}
          </p>
        )}
      </div>
      <div
        ref={pane}
        onScroll={scrollHeader ? undefined : followScroll}
        className={cn(
          "grid min-h-0 content-start gap-6 pb-6",
          !scrollHeader && "overflow-y-auto",
          narrow ? "px-5" : "px-6 pt-[18px]",
        )}
      >
        {groups.map((group) => (
          <section
            key={group.group}
            id={groupPanelId(baseId, group.group)}
            role="tabpanel"
            aria-labelledby={groupTabId(baseId, group.group)}
            className="scroll-mt-4"
          >
            <h3 className="mb-3 flex items-baseline gap-2.5 text-[0.8125rem] font-semibold">
              {group.label}
              <span className="text-muted-foreground font-normal">{group.blurb}</span>
            </h3>
            <div
              className={cn(
                "grid gap-2.5",
                !narrow && "grid-cols-[repeat(auto-fill,minmax(min(100%,18rem),1fr))]",
              )}
            >
              {group.cards.map((card) => (
                <RowCard
                  key={card.type}
                  card={card}
                  onPage={typesOnPage.has(card.type)}
                  pageLabel={pageLabel}
                  compact={narrow}
                  onPick={(presetKey) => onPick(card, presetKey)}
                />
              ))}
            </div>
          </section>
        ))}
      </div>
    </div>
  );
}
