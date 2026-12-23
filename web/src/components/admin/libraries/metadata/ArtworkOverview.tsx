// The Metadata Manager title editor's Artwork tab: a master-detail workspace
// pairing every artwork slot and its lock on the left with the provider picker
// and upload on the right. Curators without image-edit access see the slots
// and locks only.
import { useMemo, useState } from "react";
import { ImageIcon, Loader2, Lock, Unlock } from "lucide-react";
import type { ItemDetail } from "@/api/types";
import { useCatalogItemDetail, useCatalogSeriesSeasons } from "@/hooks/queries/catalogRead";
import {
  useItemImages,
  useItemLockListWritePending,
  useUpdateItemMetadata,
} from "@/hooks/queries/items";
import { ArtworkImg } from "@/components/ArrangeSeasonsRows";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import ImageSelectorTab from "@/components/ImageSelectorTab";
import {
  FIELD_BACKDROP,
  FIELD_IMAGES,
  FIELD_LOGO,
  FIELD_POSTER,
  toggleLockedField,
} from "@/components/EditMetadataDialog.form";
import { Button } from "@/components/ui/button";
import { numberText, useT } from "@/i18n";
import { cn } from "@/lib/utils";
import { RefreshErrorNotice, SlotLockToggle } from "./metadataControls";

// Each image's own lock. FIELD_IMAGES on a movie or series still locks all of
// its artwork, including its seasons' and episodes'.
const SLOT_LOCK = {
  poster: FIELD_POSTER,
  backdrop: FIELD_BACKDROP,
  logo: FIELD_LOGO,
} as const;
type Slot = keyof typeof SLOT_LOCK;

type ArtworkTarget =
  | { kind: "item"; slot: Slot }
  | { kind: "season"; contentId: string; slot: "poster" | "backdrop" };

function sameTarget(a: ArtworkTarget, b: ArtworkTarget): boolean {
  if (a.kind !== b.kind || a.slot !== b.slot) return false;
  return a.kind === "item" || a.contentId === (b as typeof a).contentId;
}

export function ArtworkOverview({
  item,
  canEditImages = true,
}: {
  item: ItemDetail;
  /** False for a curator who may lock artwork but not search or upload images. */
  canEditImages?: boolean;
}) {
  const t = useT();
  const allLocked = item.locked_fields?.includes(FIELD_IMAGES) ?? false;
  const update = useUpdateItemMetadata(item.content_id);
  const writing = useItemLockListWritePending(item.content_id);
  const {
    data: seasonsData,
    isError: seasonsError,
    isFetching: seasonsFetching,
    refetch: refetchSeasons,
  } = useCatalogSeriesSeasons(item.type === "series" ? item.content_id : undefined);
  const seasons = seasonsData?.seasons ?? [];
  const { data: itemImagesData } = useItemImages(item.content_id, canEditImages);

  const [target, setTarget] = useState<ArtworkTarget>({ kind: "item", slot: "poster" });
  const [pickerDirty, setPickerDirty] = useState(false);
  const [pendingTarget, setPendingTarget] = useState<ArtworkTarget | null>(null);
  const [seenItemId, setSeenItemId] = useState(item.content_id);
  if (item.content_id !== seenItemId) {
    setSeenItemId(item.content_id);
    setTarget({ kind: "item", slot: "poster" });
    setPendingTarget(null);
    setPickerDirty(false);
  }

  const requestTarget = (next: ArtworkTarget) => {
    if (sameTarget(target, next)) return;
    if (pickerDirty) {
      setPendingTarget(next);
      return;
    }
    setTarget(next);
  };

  const slotCounts = useMemo(() => {
    const counts: Record<Slot, number> = { poster: 0, backdrop: 0, logo: 0 };
    for (const img of itemImagesData?.images ?? []) {
      if (img.type === "poster" || img.type === "backdrop" || img.type === "logo") {
        counts[img.type] += 1;
      }
    }
    return counts;
  }, [itemImagesData]);

  const lockAllHint = allLocked
    ? item.type === "series"
      ? t("web.admin.metadata.artwork.allLockedShow")
      : t("web.admin.metadata.artwork.allLocked")
    : t("web.admin.metadata.artwork.intro");

  const toggleAllLock = () =>
    update.mutate({
      locked_fields: toggleLockedField(item.locked_fields, FIELD_IMAGES, !allLocked),
    });

  // Curators can lock artwork but cannot browse providers or upload images.
  if (!canEditImages) {
    return (
      <div className="min-h-0 flex-1 space-y-6 overflow-y-auto p-4 sm:p-6">
        <div className="bg-muted/30 border-border/60 flex flex-wrap items-center justify-between gap-3 rounded-xl border px-4 py-3 text-sm">
          <div className="flex min-w-0 items-center gap-2">
            {allLocked ? (
              <Lock className="size-4 shrink-0 text-amber-800 dark:text-amber-300" aria-hidden />
            ) : (
              <Unlock className="text-muted-foreground size-4 shrink-0" aria-hidden />
            )}
            <span>{lockAllHint}</span>
          </div>
          <Button size="sm" variant="outline" disabled={writing} onClick={toggleAllLock}>
            {t(
              allLocked
                ? "web.admin.metadata.artwork.unlockAll"
                : "web.admin.metadata.artwork.lockAll",
            )}
          </Button>
        </div>

        <section>
          <h3 className="text-muted-foreground mb-3 text-xs font-semibold tracking-wide uppercase">
            {t(
              item.type === "series"
                ? "web.admin.metadata.artwork.show"
                : "web.admin.metadata.artwork.movie",
            )}
          </h3>
          <div className="grid grid-cols-1 items-start gap-4 sm:grid-cols-[repeat(auto-fill,minmax(220px,1fr))]">
            {(
              [
                ["poster", t("web.admin.metadata.artwork.poster"), item.poster_url],
                ["backdrop", t("web.admin.metadata.artwork.backdrop"), item.backdrop_url],
                ["logo", t("web.admin.metadata.artwork.logo"), item.logo_url],
              ] as const
            ).map(([slot, label, src]) => (
              <CuratorArtworkCard
                key={slot}
                owner={item}
                slot={slot}
                label={label}
                src={src}
                inheritedLock={allLocked}
              />
            ))}
          </div>
        </section>

        {item.type === "series" && seasonsError && (
          <RefreshErrorNotice isFetching={seasonsFetching} onRetry={() => void refetchSeasons()} />
        )}

        {seasons.length > 0 && (
          <section>
            <h3 className="text-muted-foreground mb-3 text-xs font-semibold tracking-wide uppercase">
              {t("web.admin.metadata.artwork.seasonPosters")}
            </h3>
            <div className="grid grid-cols-2 items-start gap-3 sm:grid-cols-[repeat(auto-fill,minmax(165px,1fr))]">
              {seasons.map((s) => (
                <CuratorSeasonArtworkCard
                  key={s.content_id}
                  contentId={s.content_id}
                  slot="poster"
                  label={s.title}
                  inheritedLock={allLocked}
                />
              ))}
            </div>
          </section>
        )}

        {seasons.length > 0 && (
          <section>
            <h3 className="text-muted-foreground mb-3 text-xs font-semibold tracking-wide uppercase">
              {t("web.admin.metadata.artwork.seasonBackdrops")}
            </h3>
            <div className="grid grid-cols-1 items-start gap-3 sm:grid-cols-[repeat(auto-fill,minmax(240px,1fr))]">
              {seasons.map((s) => (
                <CuratorSeasonArtworkCard
                  key={s.content_id}
                  contentId={s.content_id}
                  slot="backdrop"
                  label={s.title}
                  inheritedLock={allLocked}
                />
              ))}
            </div>
          </section>
        )}
      </div>
    );
  }

  const lockAllButton = (compact: boolean) => (
    <Button
      size="sm"
      variant="outline"
      disabled={writing}
      title={lockAllHint}
      onClick={toggleAllLock}
      className={cn(
        "text-xs",
        compact ? "h-7 px-2.5" : "w-full justify-center",
        allLocked &&
          "border-amber-500/40 bg-amber-500/10 text-amber-800 hover:bg-amber-500/15 hover:text-amber-900 dark:text-amber-300 dark:hover:text-amber-200",
      )}
    >
      {allLocked ? (
        <Lock className="size-3.5" aria-hidden />
      ) : (
        <Unlock className="size-3.5" aria-hidden />
      )}
      {t(allLocked ? "web.admin.metadata.artwork.unlockAll" : "web.admin.metadata.artwork.lockAll")}
    </Button>
  );

  return (
    <div className="@container/artwork flex min-h-0 flex-1 flex-col">
      <div className="flex min-h-0 flex-1 flex-col @3xl/artwork:flex-row">
        {/* Master rail: horizontal slot strip below 768px container width (phone, portrait tablet);
          vertical side rail from 768px up. */}
        <aside className="border-border/60 bg-muted/20 flex shrink-0 flex-col border-b @3xl/artwork:w-72 @3xl/artwork:border-e @3xl/artwork:border-b-0 @5xl/artwork:w-80">
          {/* Narrow header with Lock All inline so slot cards stay one horizontal strip */}
          <div className="flex items-center justify-between gap-2 px-3 pt-2.5 pb-1.5 @3xl/artwork:hidden">
            <h3 className="text-muted-foreground text-[0.6875rem] font-semibold tracking-wider uppercase">
              {t(
                item.type === "series"
                  ? "web.admin.metadata.artwork.show"
                  : "web.admin.metadata.artwork.movie",
              )}
            </h3>
            {lockAllButton(true)}
          </div>

          {item.type === "series" && seasonsError && (
            <RefreshErrorNotice
              isFetching={seasonsFetching}
              onRetry={() => void refetchSeasons()}
              className="mx-3 mb-2 @3xl/artwork:mt-3 @3xl/artwork:mb-0"
            />
          )}

          <div className="flex min-h-0 gap-2 overflow-x-auto px-3 pb-3 @3xl/artwork:flex-1 @3xl/artwork:flex-col @3xl/artwork:gap-4 @3xl/artwork:overflow-x-visible @3xl/artwork:overflow-y-auto @3xl/artwork:p-3">
            <div className="flex shrink-0 gap-2 @3xl/artwork:flex-col @3xl/artwork:gap-1.5">
              <h3 className="text-muted-foreground hidden px-1 text-[0.6875rem] font-semibold tracking-wider uppercase @3xl/artwork:block">
                {t(
                  item.type === "series"
                    ? "web.admin.metadata.artwork.show"
                    : "web.admin.metadata.artwork.movie",
                )}
              </h3>
              {(
                [
                  ["poster", t("web.admin.metadata.artwork.poster"), item.poster_url],
                  ["backdrop", t("web.admin.metadata.artwork.backdrop"), item.backdrop_url],
                  ["logo", t("web.admin.metadata.artwork.logo"), item.logo_url],
                ] as const
              ).map(([slot, label, src]) => (
                <SlotRailRow
                  key={slot}
                  owner={item}
                  slot={slot}
                  label={label}
                  src={src}
                  count={itemImagesData ? slotCounts[slot] : undefined}
                  active={target.kind === "item" && target.slot === slot}
                  inheritedLock={allLocked}
                  onSelect={() => requestTarget({ kind: "item", slot })}
                />
              ))}
            </div>

            {seasons.length > 0 && (
              <>
                <div className="bg-border/60 my-1 w-px shrink-0 @3xl/artwork:hidden" aria-hidden />
                <div className="flex shrink-0 gap-2 @3xl/artwork:flex-col @3xl/artwork:gap-1.5">
                  <h3 className="text-muted-foreground hidden px-1 text-[0.6875rem] font-semibold tracking-wider uppercase @3xl/artwork:block">
                    {t("web.admin.metadata.artwork.seasonPosters")}
                  </h3>
                  {seasons.map((s) => (
                    <SeasonSlotRailRow
                      key={`${s.content_id}:poster`}
                      contentId={s.content_id}
                      slot="poster"
                      label={s.title}
                      active={
                        target.kind === "season" &&
                        target.contentId === s.content_id &&
                        target.slot === "poster"
                      }
                      inheritedLock={allLocked}
                      onSelect={() =>
                        requestTarget({ kind: "season", contentId: s.content_id, slot: "poster" })
                      }
                    />
                  ))}
                </div>
                <div className="bg-border/60 my-1 w-px shrink-0 @3xl/artwork:hidden" aria-hidden />
                <div className="flex shrink-0 gap-2 @3xl/artwork:flex-col @3xl/artwork:gap-1.5">
                  <h3 className="text-muted-foreground hidden px-1 text-[0.6875rem] font-semibold tracking-wider uppercase @3xl/artwork:block">
                    {t("web.admin.metadata.artwork.seasonBackdrops")}
                  </h3>
                  {seasons.map((s) => (
                    <SeasonSlotRailRow
                      key={`${s.content_id}:backdrop`}
                      contentId={s.content_id}
                      slot="backdrop"
                      label={s.title}
                      active={
                        target.kind === "season" &&
                        target.contentId === s.content_id &&
                        target.slot === "backdrop"
                      }
                      inheritedLock={allLocked}
                      onSelect={() =>
                        requestTarget({ kind: "season", contentId: s.content_id, slot: "backdrop" })
                      }
                    />
                  ))}
                </div>
              </>
            )}
          </div>

          <div className="border-border/60 hidden shrink-0 border-t p-2.5 @3xl/artwork:block">
            {lockAllButton(false)}
          </div>
        </aside>

        {/* Detail pane: provider picker and upload for the selected slot */}
        <div className="flex min-h-0 min-w-0 flex-1 flex-col p-4 sm:p-5">
          {target.kind === "item" ? (
            <ImageSelectorTab
              key={item.content_id}
              item={item}
              controlledTab={target.slot}
              enabled
              inline
              onDirtyChange={setPickerDirty}
            />
          ) : (
            <SeasonImagePicker
              contentId={target.contentId}
              slot={target.slot}
              onDirtyChange={setPickerDirty}
            />
          )}
        </div>
      </div>

      <ConfirmDialog
        open={pendingTarget !== null}
        onOpenChange={(open) => {
          if (!open) setPendingTarget(null);
        }}
        title={t("web.shell.unsavedChanges.title")}
        description={t("web.shell.unsavedChanges.description")}
        confirmLabel={t("web.shell.unsavedChanges.discard")}
        variant="destructive"
        onConfirm={() => {
          if (!pendingTarget) return;
          const next = pendingTarget;
          setPendingTarget(null);
          setPickerDirty(false);
          setTarget(next);
        }}
      />
    </div>
  );
}

function SeasonImagePicker({
  contentId,
  slot,
  onDirtyChange,
}: {
  contentId: string;
  slot: "poster" | "backdrop";
  onDirtyChange?: (dirty: boolean) => void;
}) {
  const t = useT();
  const { data: season, isLoading, isError, isFetching, refetch } = useCatalogItemDetail(contentId);
  if (isLoading && !season) {
    return (
      <div className="flex flex-1 items-center justify-center">
        <Loader2 className="text-muted-foreground size-6 animate-spin" />
      </div>
    );
  }
  if (!season) {
    return (
      <div
        role="alert"
        className="flex flex-1 flex-col items-center justify-center gap-3 p-6 text-center"
      >
        <p className="text-muted-foreground text-sm">{t("web.admin.metadata.loadFailed")}</p>
        <Button size="sm" variant="outline" disabled={isFetching} onClick={() => void refetch()}>
          {t("web.admin.metadata.retry")}
        </Button>
      </div>
    );
  }
  return (
    <div className="flex min-h-0 flex-1 flex-col gap-2">
      {isError && <RefreshErrorNotice isFetching={isFetching} onRetry={() => void refetch()} />}
      <ImageSelectorTab
        key={season.content_id}
        item={season}
        controlledTab={slot}
        enabled
        inline
        onDirtyChange={onDirtyChange}
      />
    </div>
  );
}

function SeasonSlotRailRow({
  contentId,
  slot,
  label,
  active,
  inheritedLock,
  onSelect,
}: {
  contentId: string;
  slot: "poster" | "backdrop";
  label: string;
  active: boolean;
  inheritedLock: boolean;
  onSelect: () => void;
}) {
  const t = useT();
  const { data: season, isError, isFetching, refetch } = useCatalogItemDetail(contentId);
  const slotName = t(
    slot === "poster" ? "web.admin.metadata.artwork.poster" : "web.admin.metadata.artwork.backdrop",
  );
  const seasonImagesLocked = season?.locked_fields?.includes(FIELD_IMAGES) ?? false;
  return (
    <SlotRailRow
      owner={season}
      slot={slot}
      label={label}
      slotName={slotName}
      src={slot === "poster" ? season?.poster_url : season?.backdrop_url}
      active={active}
      inheritedLock={inheritedLock || seasonImagesLocked}
      onSelect={onSelect}
      refreshError={isError}
      retrying={isFetching}
      onRetry={() => void refetch()}
    />
  );
}

const SEPARATOR = "·";

function SlotRailRow({
  owner,
  slot,
  label,
  slotName,
  src,
  count,
  active,
  inheritedLock,
  onSelect,
  refreshError,
  retrying,
  onRetry,
}: {
  owner: ItemDetail | undefined;
  slot: Slot;
  label: string;
  /** Distinguishes season Poster from season Backdrop when section headers are hidden. */
  slotName?: string;
  src?: string;
  count?: number;
  active: boolean;
  inheritedLock: boolean;
  onSelect: () => void;
  refreshError?: boolean;
  retrying?: boolean;
  onRetry?: () => void;
}) {
  const t = useT();
  const locked = inheritedLock || (owner?.locked_fields?.includes(SLOT_LOCK[slot]) ?? false);
  const wide = slot !== "poster";
  const contain = slot === "logo";
  const lockTargetName = slotName ? `${label} ${slotName}` : label;

  return (
    <div
      className={cn(
        "bg-card flex shrink-0 flex-col overflow-hidden rounded-lg border transition-colors @3xl/artwork:w-full",
        wide ? "w-56" : "w-48",
        active
          ? "border-primary bg-primary/8"
          : locked
            ? "border-amber-500/35 hover:border-amber-500/55"
            : "border-border/60 hover:border-foreground/20",
      )}
    >
      <div className="flex items-center gap-1 pe-1.5">
        <button
          type="button"
          onClick={onSelect}
          aria-current={active ? "true" : undefined}
          className="focus-visible:ring-ring/50 flex min-w-0 flex-1 items-center gap-2.5 rounded-lg p-2 text-start outline-none focus-visible:ring-[3px]"
        >
          <div
            className={cn(
              "bg-muted border-border/50 shrink-0 overflow-hidden rounded border",
              wide ? "aspect-video w-20 @3xl/artwork:w-24" : "aspect-[2/3] w-11 @3xl/artwork:w-14",
              contain &&
                "bg-[repeating-conic-gradient(var(--muted)_0_25%,transparent_0_50%)] bg-[length:10px_10px]",
            )}
          >
            {src ? (
              <ArtworkImg
                src={src}
                className={cn("h-full w-full", contain ? "object-contain p-1.5" : "object-cover")}
              />
            ) : (
              <div className="text-muted-foreground flex h-full items-center justify-center">
                <ImageIcon className="size-4 opacity-50" aria-hidden />
              </div>
            )}
          </div>
          <div className="min-w-0 flex-1">
            <div dir="auto" className="bidi-text truncate text-xs font-medium">
              {label}
            </div>
            <div className="text-muted-foreground flex items-center gap-1 truncate text-[0.6875rem] tabular-nums">
              {slotName ? (
                <>
                  <span className="shrink-0">{slotName}</span>
                  <span aria-hidden>{SEPARATOR}</span>
                </>
              ) : null}
              <span className="truncate">
                {src ? t("web.item.images.current") : t("web.admin.metadata.artwork.none")}
              </span>
              {count !== undefined && count > 0 ? (
                <>
                  <span aria-hidden>{SEPARATOR}</span>
                  <span>{numberText(count)}</span>
                </>
              ) : null}
            </div>
          </div>
        </button>
        <SlotLockToggle
          owner={owner}
          field={SLOT_LOCK[slot]}
          inheritedLock={inheritedLock}
          iconOnly
          label={t("web.admin.metadata.lock.slot", { name: lockTargetName })}
          lockedHint={t("web.admin.metadata.lock.lockedHint")}
          unlockedHint={t("web.admin.metadata.lock.unlockedHint")}
          stateClassName={(isLocked) =>
            isLocked
              ? "bg-amber-500/12 text-amber-800 hover:bg-amber-500/20 hover:text-amber-900 dark:text-amber-300 dark:hover:text-amber-200"
              : "text-muted-foreground/70 hover:bg-muted hover:text-foreground"
          }
        />
      </div>
      {refreshError && onRetry ? (
        <div
          role="alert"
          className="border-destructive/25 bg-destructive/10 text-destructive-label flex items-center justify-between gap-2 border-t px-2 py-1 text-[0.6875rem]"
        >
          <span className="truncate">{t("web.admin.metadata.loadFailed")}</span>
          <button
            type="button"
            disabled={retrying}
            onClick={onRetry}
            className="focus-visible:ring-ring/50 shrink-0 font-medium underline underline-offset-2 outline-none focus-visible:ring-[2px] disabled:opacity-50"
          >
            {t("web.admin.metadata.retry")}
          </button>
        </div>
      ) : null}
    </div>
  );
}

function CuratorSeasonArtworkCard(props: {
  contentId: string;
  slot: "poster" | "backdrop";
  label: string;
  inheritedLock: boolean;
}) {
  const t = useT();
  const { data: season, isError, isFetching, refetch } = useCatalogItemDetail(props.contentId);
  const slotName = t(
    props.slot === "poster"
      ? "web.admin.metadata.artwork.poster"
      : "web.admin.metadata.artwork.backdrop",
  );
  const seasonImagesLocked = season?.locked_fields?.includes(FIELD_IMAGES) ?? false;
  return (
    <CuratorArtworkCard
      owner={season}
      slot={props.slot}
      label={props.label}
      slotName={slotName}
      src={props.slot === "poster" ? season?.poster_url : season?.backdrop_url}
      inheritedLock={props.inheritedLock || seasonImagesLocked}
      refreshError={isError}
      retrying={isFetching}
      onRetry={() => void refetch()}
    />
  );
}

function CuratorArtworkCard({
  owner,
  slot,
  label,
  slotName,
  src,
  inheritedLock,
  refreshError,
  retrying,
  onRetry,
}: {
  owner: ItemDetail | undefined;
  slot: Slot;
  label: string;
  slotName?: string;
  src?: string;
  inheritedLock: boolean;
  refreshError?: boolean;
  retrying?: boolean;
  onRetry?: () => void;
}) {
  const t = useT();
  const locked = inheritedLock || (owner?.locked_fields?.includes(SLOT_LOCK[slot]) ?? false);
  const wide = slot !== "poster";
  const contain = slot === "logo";
  const lockTargetName = slotName ? `${label} ${slotName}` : label;
  return (
    <div
      className={cn(
        "bg-card flex min-w-0 flex-col gap-2 rounded-xl border p-2.5",
        locked ? "border-amber-500/40" : "border-border/60",
      )}
    >
      <div className="flex min-w-0 items-center justify-between gap-2">
        <span dir="auto" className="bidi-text truncate text-xs font-medium">
          {label}
        </span>
        <SlotLockToggle
          owner={owner}
          field={SLOT_LOCK[slot]}
          inheritedLock={inheritedLock}
          label={t("web.admin.metadata.lock.slot", { name: lockTargetName })}
          lockedHint={t("web.admin.metadata.lock.lockedHint")}
          unlockedHint={t("web.admin.metadata.lock.unlockedHint")}
          stateClassName={(isLocked) =>
            isLocked
              ? "text-amber-800 hover:text-amber-900 dark:text-amber-300 dark:hover:text-amber-200"
              : "text-muted-foreground/70 hover:text-muted-foreground"
          }
        />
      </div>
      {refreshError && onRetry ? (
        <div
          role="alert"
          className="border-destructive/25 bg-destructive/10 text-destructive-label flex items-center justify-between gap-2 rounded-md border px-2 py-1 text-[0.6875rem]"
        >
          <span className="truncate">{t("web.admin.metadata.loadFailed")}</span>
          <button
            type="button"
            disabled={retrying}
            onClick={onRetry}
            className="focus-visible:ring-ring/50 shrink-0 font-medium underline underline-offset-2 outline-none focus-visible:ring-[2px] disabled:opacity-50"
          >
            {t("web.admin.metadata.retry")}
          </button>
        </div>
      ) : null}
      <div
        className={cn(
          "bg-muted overflow-hidden rounded-md",
          wide ? "aspect-video" : "aspect-[2/3]",
          contain &&
            "bg-[repeating-conic-gradient(var(--muted)_0_25%,transparent_0_50%)] bg-[length:16px_16px]",
        )}
      >
        {src ? (
          <ArtworkImg
            src={src}
            className={cn("h-full w-full", contain ? "object-contain p-2" : "object-cover")}
          />
        ) : (
          <div className="text-muted-foreground flex h-full items-center justify-center text-xs">
            {t("web.admin.metadata.artwork.none")}
          </div>
        )}
      </div>
    </div>
  );
}
