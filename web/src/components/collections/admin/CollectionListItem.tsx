import type { CSSProperties, ReactNode, Ref } from "react";
import { Check, EyeOff, Layers, Loader2, Pin } from "lucide-react";

import type { LibraryCollection } from "@/api/types";
import {
  Grip,
  ListRow,
  MetaDot,
  type ListRowProps,
  type ListRowSelection,
} from "@/components/calm/ListRow";
import { PosterPeek } from "@/components/calm/PosterPeek";
import { PosterArt } from "@/components/calm/PosterTile";
import type { PeekRequest } from "@/components/calm/usePeekLimiter";
import { formatRelativeTime } from "@/lib/date";
import { rowTag, showOnTabsLabel } from "@/lib/collections/adminList";
import {
  hiddenFromTab,
  hiddenTag,
  onHome,
  pinnedTag,
  syncReasonText,
} from "@/lib/collections/copy";
import { collectionKindLabel, collectionKindOf } from "@/lib/collections/types";
import { hasArabicScript } from "@/lib/direction";
import { cn } from "@/lib/utils";
import { useAppLanguage, useT } from "@/i18n";
import { formatLocale, joinList } from "@/lib/appLocale";

const TAG =
  "inline-flex min-h-[22px] shrink-0 items-center gap-1 rounded-full px-2 text-[0.71875rem] font-semibold";

function Tag({ collection, visible }: { collection: LibraryCollection; visible: boolean }) {
  useAppLanguage();
  const tag = rowTag({ ...collection, visibility: visible ? "visible" : "hidden" });
  if (tag === "home")
    return (
      <span className={cn(TAG, "bg-success/15 text-success ring-success/30 ring-1 ring-inset")}>
        <Check aria-hidden className="size-3" />
        {onHome()}
      </span>
    );
  if (tag === "hidden")
    return (
      <span
        className={cn(TAG, "text-muted-foreground ring-border ring-1 ring-inset max-sm:hidden")}
      >
        <EyeOff aria-hidden className="size-3" />
        {hiddenFromTab()}
      </span>
    );
  return null;
}

/** Failed or syncing lists say so at the end of the meta line; a healthy sync stays quiet. */
function SyncStatus({ collection, syncing }: { collection: LibraryCollection; syncing: boolean }) {
  const t = useT();
  if (syncing || collection.last_sync_status === "running")
    return (
      <>
        <MetaDot />
        <Loader2 aria-hidden className="me-1 inline size-3 animate-spin align-[-1px]" />
        {t("web.collections.list.syncingNow")}
      </>
    );
  // A sync that read nothing for a reason the server names failed, whatever its status.
  const message = syncReasonText(collection.last_sync_reason) ?? collection.last_sync_message;
  if (collection.last_sync_status !== "failed" && !collection.last_sync_reason) return null;
  const when = formatRelativeTime(collection.last_sync_at);
  return (
    <>
      <span className="max-sm:hidden">
        <MetaDot />
      </span>
      <span
        title={message || undefined}
        className="text-destructive font-medium max-sm:block max-sm:whitespace-normal"
      >
        {when
          ? t("web.collections.list.syncFailedWhen", { when })
          : t("web.collections.list.syncFailed")}
        {message ? (
          <span className="sr-only">
            {t("web.collections.list.syncFailedMessage", { message })}
          </span>
        ) : null}
      </span>
    </>
  );
}

interface ListItemProps {
  variant?: "row";
  collection: LibraryCollection;
  /** Every library it's in, by name. */
  libraryNames: readonly string[];
  /** False when one library is selected: every row is in it, so the meta line leaves it out. */
  showLibraries: boolean;
  peek: PeekRequest | null;
  /** The switch, which may run ahead of the saved `visibility` while a change saves. */
  visible: boolean;
  syncing: boolean;
  switchDisabled?: boolean;
  onVisibleChange: (visible: boolean) => void;
  onOpen: () => void;
  menu: ReactNode;
  /** Select mode: a checkbox at the start of the row. */
  selection?: ListRowSelection;
}

/**
 * One server collection on the List: its peek, name and at most one tag, the
 * meta line "type · libraries · N titles", the Collections tab switch and ⋯.
 * A hidden collection keeps a full row with a dimmed peek, because Home rows
 * can still show it. Clicking the row opens the editor.
 */
function ListItem({
  collection,
  libraryNames,
  showLibraries,
  peek,
  visible,
  syncing,
  switchDisabled,
  onVisibleChange,
  onOpen,
  menu,
  selection,
}: ListItemProps) {
  const t = useT();
  const titles = collection.item_count;
  return (
    <ListRow
      id={collection.id}
      selection={selection}
      title={collection.title}
      titleDir="auto"
      collapsed={false}
      collapsedText={null}
      art={
        <div className={cn(!visible && "opacity-45")}>
          <PosterPeek icon={Layers} request={peek} />
        </div>
      }
      tags={<Tag collection={collection} visible={visible} />}
      meta={
        <>
          {collectionKindLabel(collectionKindOf(collection.collection_type))}
          {showLibraries && libraryNames.length > 0 ? (
            <>
              <MetaDot />
              {joinList(libraryNames)}
            </>
          ) : null}
          <MetaDot />
          {t("web.collections.metaLine.titleCount", {
            count: titles,
            shown: titles.toLocaleString(formatLocale()),
          })}
          <SyncStatus collection={collection} syncing={syncing} />
        </>
      }
      shown={{
        checked: visible,
        disabled: switchDisabled,
        label: showOnTabsLabel(collection.title, libraryNames),
        onChange: onVisibleChange,
      }}
      menu={menu}
      onOpen={onOpen}
    />
  );
}

/** The pin glyph that marks a pinned collection: pinned state is a glyph, never a tag. */
export function PinGlyph({ className }: { className?: string }) {
  useAppLanguage();
  return (
    <span
      role="img"
      aria-label={pinnedTag()}
      title={pinnedTag()}
      className={cn("inline-flex", className)}
    >
      <Pin aria-hidden className="size-full" />
    </span>
  );
}

interface CompactItemProps {
  variant: "compact";
  collection: LibraryCollection;
  visible: boolean;
  /** Pinned to the start of its shelf, which may run ahead of the saved `featured`. */
  pinned?: boolean;
  /** The grip, from the sortable shelf. None on phones, where ⋯ moves it instead. */
  handleProps?: ListRowProps["handleProps"];
  menu: ReactNode;
  onOpen: () => void;
  ref?: Ref<HTMLLIElement>;
  style?: CSSProperties;
  dragging?: boolean;
}

/**
 * One collection on an Arrange shelf: grip, its poster, name and "type · N
 * titles", the pin when it's pinned, a Hidden tag when it's off the
 * Collections tab, and ⋯. A hidden collection stays on its shelf, dimmed,
 * because Home rows can still show it.
 */
function CompactItem({
  collection,
  visible,
  pinned = false,
  handleProps,
  menu,
  onOpen,
  ref,
  style,
  dragging,
}: CompactItemProps) {
  const t = useT();
  const titles = collection.item_count;
  return (
    <li
      ref={ref}
      style={style}
      data-collection-id={collection.id}
      className={cn(
        "bg-card/60 border-border/80 hover:bg-accent/50 relative grid min-h-[54px] items-center gap-2.5 rounded-[14px] border py-1.5 pe-1.5",
        handleProps
          ? "grid-cols-[28px_30px_minmax(0,1fr)_auto_auto] ps-1"
          : "grid-cols-[30px_minmax(0,1fr)_auto_auto] ps-3",
        dragging && "bg-surface-raised z-10 shadow-lg",
      )}
    >
      {handleProps ? (
        <Grip title={collection.title} collapsed={false} handleProps={handleProps} />
      ) : null}
      <PosterArt
        posterUrl={collection.poster_url}
        thumbhash={collection.poster_thumbhash}
        className={cn(
          "ring-border/60 h-[42px] w-[30px] rounded-[5px] ring-1",
          !visible && "opacity-45",
        )}
      />
      <div className={cn("min-w-0 cursor-pointer", !visible && "opacity-60")} onClick={onOpen}>
        <p
          dir="auto"
          className="bidi-text truncate text-[0.875rem] font-semibold tracking-[-0.01em]"
          data-cursive={hasArabicScript(collection.title) || undefined}
        >
          {collection.title}
        </p>
        <p className="text-muted-foreground truncate text-[0.78125rem]">
          {collectionKindLabel(collectionKindOf(collection.collection_type))}
          <MetaDot />
          {t("web.collections.metaLine.titleCount", {
            count: titles,
            shown: titles.toLocaleString(formatLocale()),
          })}
        </p>
      </div>
      <span className="inline-flex items-center gap-2">
        {pinned ? <PinGlyph className="text-muted-foreground size-3.5" /> : null}
        {visible ? null : (
          <span
            className={cn(TAG, "text-muted-foreground ring-border font-medium ring-1 ring-inset")}
          >
            <EyeOff aria-hidden className="size-3" />
            {hiddenTag()}
          </span>
        )}
      </span>
      {menu}
    </li>
  );
}

/**
 * A server collection on the List (`variant` "row", the default), or as a
 * card on an Arrange shelf (`variant="compact"`).
 */
export function CollectionListItem(props: ListItemProps | CompactItemProps) {
  return props.variant === "compact" ? <CompactItem {...props} /> : <ListItem {...props} />;
}

/** The heads of the List's two columns: how many collections, and what the switch means. */
export function CollectionColumnHeader({ count }: { count: number }) {
  const t = useT();
  return (
    <div className="text-muted-foreground flex items-center justify-between px-4 pt-1 pb-2 text-[0.78125rem]">
      <span role="status">{t("web.collections.shelves.count", { count, count_text: count })}</span>
      <span aria-hidden className="pe-14 max-lg:pe-16">
        {t("web.collections.admin.onCollectionsTab")}
      </span>
    </div>
  );
}
