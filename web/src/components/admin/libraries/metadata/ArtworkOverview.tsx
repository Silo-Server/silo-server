// The Metadata Manager title editor's Artwork tab: every image of a movie or
// series and its seasons, each with its own lock, and the lock toggle the
// episode rows share.
import { Lock, Unlock } from "lucide-react";
import type { ItemDetail } from "@/api/types";
import { useCatalogItemDetail, useCatalogSeriesSeasons } from "@/hooks/queries/catalogRead";
import { useItemLockListWritePending, useUpdateItemMetadata } from "@/hooks/queries/items";
import { ArtworkImg } from "@/components/ArrangeSeasonsRows";
import {
  FIELD_BACKDROP,
  FIELD_IMAGES,
  FIELD_LOGO,
  FIELD_POSTER,
} from "@/components/EditMetadataDialog.form";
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
        owner && update.mutate({ locked_fields: toggled(owner.locked_fields, field, !ownLock) })
      }
      className={cn(
        "focus-visible:ring-ring/50 inline-flex min-h-6 items-center gap-1 rounded-md px-1.5 text-[0.625rem] font-medium outline-none focus-visible:ring-[3px] disabled:cursor-not-allowed",
        className,
        stateClassName(locked),
      )}
    >
      {locked ? <Lock className="size-3" aria-hidden /> : <Unlock className="size-3" aria-hidden />}
      {locked ? t("web.admin.metadata.lock.locked") : null}
    </button>
  );
}

// Each image's own lock. FIELD_IMAGES on a movie or series still locks all of
// its artwork, including its seasons' and episodes'.
const SLOT_LOCK = {
  poster: FIELD_POSTER,
  backdrop: FIELD_BACKDROP,
  logo: FIELD_LOGO,
} as const;
type Slot = keyof typeof SLOT_LOCK;

export function ArtworkOverview({
  item,
  onEditItemArtwork,
  onEditSeasonArtwork,
}: {
  item: ItemDetail;
  /** Absent for a caller who may not change artwork, only lock it. */
  onEditItemArtwork?: () => void;
  onEditSeasonArtwork?: (seasonNum: number) => void;
}) {
  const t = useT();
  const allLocked = item.locked_fields?.includes(FIELD_IMAGES) ?? false;
  const update = useUpdateItemMetadata(item.content_id);
  const writing = useItemLockListWritePending(item.content_id);
  const { data } = useCatalogSeriesSeasons(item.type === "series" ? item.content_id : undefined);
  const seasons = data?.seasons ?? [];

  return (
    <div className="space-y-6">
      <div className="bg-card border-border/60 flex flex-wrap items-center justify-between gap-3 rounded-xl border px-4 py-3 text-sm">
        <div className="flex min-w-0 items-center gap-2">
          {allLocked ? (
            <Lock className="size-4 shrink-0 text-amber-500" aria-hidden />
          ) : (
            <Unlock className="text-muted-foreground size-4 shrink-0" aria-hidden />
          )}
          <span>
            {allLocked
              ? item.type === "series"
                ? t("web.admin.metadata.artwork.allLockedShow")
                : t("web.admin.metadata.artwork.allLocked")
              : t("web.admin.metadata.artwork.intro")}
          </span>
        </div>
        <Button
          size="sm"
          variant="outline"
          disabled={writing}
          onClick={() =>
            update.mutate({ locked_fields: toggled(item.locked_fields, FIELD_IMAGES, !allLocked) })
          }
        >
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
        <div className="grid grid-cols-2 items-start gap-4 sm:grid-cols-[repeat(auto-fill,minmax(160px,1fr))]">
          {(
            [
              ["poster", t("web.admin.metadata.artwork.poster"), item.poster_url],
              ["backdrop", t("web.admin.metadata.artwork.backdrop"), item.backdrop_url],
              ["logo", t("web.admin.metadata.artwork.logo"), item.logo_url],
            ] as const
          ).map(([slot, label, src]) => (
            <ArtworkSlot
              key={slot}
              owner={item}
              slot={slot}
              label={label}
              src={src}
              inheritedLock={allLocked}
              onChange={onEditItemArtwork}
            />
          ))}
        </div>
      </section>

      {seasons.length > 0 && (
        <section>
          <h3 className="text-muted-foreground mb-3 text-xs font-semibold tracking-wide uppercase">
            {t("web.admin.metadata.artwork.seasonPosters")}
          </h3>
          <div className="grid grid-cols-2 items-start gap-3 sm:grid-cols-[repeat(auto-fill,minmax(140px,1fr))]">
            {seasons.map((s) => (
              <SeasonArtworkSlot
                key={s.content_id}
                contentId={s.content_id}
                slot="poster"
                label={s.title}
                inheritedLock={allLocked}
                onChange={onEditSeasonArtwork && (() => onEditSeasonArtwork(s.season_number))}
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
          <div className="grid grid-cols-2 items-start gap-3 sm:grid-cols-[repeat(auto-fill,minmax(200px,1fr))]">
            {seasons.map((s) => (
              <SeasonArtworkSlot
                key={s.content_id}
                contentId={s.content_id}
                slot="backdrop"
                label={s.title}
                inheritedLock={allLocked}
                onChange={onEditSeasonArtwork && (() => onEditSeasonArtwork(s.season_number))}
              />
            ))}
          </div>
        </section>
      )}
    </div>
  );
}

function toggled(fields: number[] | undefined, field: number, on: boolean): number[] {
  const set = new Set(fields ?? []);
  if (on) set.add(field);
  else set.delete(field);
  return [...set].sort((a, b) => a - b);
}

// A season's poster or backdrop, read from the season so it shows the
// season's own image and locks.
function SeasonArtworkSlot(props: {
  contentId: string;
  slot: "poster" | "backdrop";
  label: string;
  inheritedLock: boolean;
  onChange?: () => void;
}) {
  const { data: season } = useCatalogItemDetail(props.contentId);
  return (
    <ArtworkSlot
      owner={season}
      slot={props.slot}
      label={props.label}
      src={props.slot === "poster" ? season?.poster_url : season?.backdrop_url}
      inheritedLock={props.inheritedLock}
      onChange={props.onChange}
    />
  );
}

function ArtworkSlot({
  owner,
  slot,
  label,
  src,
  inheritedLock,
  onChange,
}: {
  owner: ItemDetail | undefined;
  slot: Slot;
  label: string;
  src?: string;
  inheritedLock: boolean;
  onChange?: () => void;
}) {
  const t = useT();
  const locked = inheritedLock || (owner?.locked_fields?.includes(SLOT_LOCK[slot]) ?? false);
  const wide = slot !== "poster";
  const contain = slot === "logo";
  return (
    <div
      className={cn(
        "bg-card flex min-w-0 flex-col gap-2 rounded-xl border p-2.5",
        locked ? "border-amber-500/40" : "border-border/60",
      )}
    >
      <div className="flex min-w-0 items-center justify-between gap-2">
        <span className="truncate text-xs font-medium">{label}</span>
        <SlotLockToggle
          owner={owner}
          field={SLOT_LOCK[slot]}
          inheritedLock={inheritedLock}
          label={t("web.admin.metadata.lock.slot", { name: label })}
          lockedHint={t("web.admin.metadata.lock.lockedHint")}
          unlockedHint={t("web.admin.metadata.lock.unlockedHint")}
          stateClassName={(isLocked) =>
            isLocked
              ? "text-amber-500 hover:text-amber-400"
              : "text-muted-foreground/70 hover:text-muted-foreground"
          }
        />
      </div>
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
      {onChange && (
        <Button size="sm" variant="outline" className="w-full" onClick={onChange}>
          {t("web.admin.metadata.artwork.change")}
        </Button>
      )}
    </div>
  );
}
