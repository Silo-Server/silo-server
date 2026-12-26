import type { CollectionChannelAction } from "@/components/tv/useCollectionChannels";
import type { Ref } from "react";
import {
  Eye,
  House,
  Library as LibraryIcon,
  Pencil,
  RefreshCw,
  ShieldCheck,
  Trash2,
  Users,
} from "lucide-react";

import { ActionMenu, type ActionMenuItem } from "@/components/calm/ActionMenu";
import { POSTER_CHIP_SIZE } from "@/components/collections/posterChip";
import {
  addToHome,
  addToHomeHelp,
  addToLibraryPage,
  addToLibraryPageHelp,
  addToMyHomeHelp,
  addToMyHomeItem,
  showToOtherProfilesLabel,
  showToOtherProfilesShortHelp,
  syncNow,
} from "@/lib/collections/copy";
import type { PageRef } from "@/lib/homeRows/types";
import { useT, type Translate } from "@/i18n";

/** Where a collection can be opened: one item, or a submenu when there are several. */
export interface OpenInLibraries {
  libraries: ReadonlyArray<{ id: number; name: string }>;
  onOpen: (libraryId: number) => void;
  /** Why it can't be opened now, shown under the item. */
  disabledReason?: string;
}

function openInItem(
  t: Translate,
  { libraries, onOpen, disabledReason }: OpenInLibraries,
): ActionMenuItem {
  const shared = { icon: Eye, disabled: Boolean(disabledReason), help: disabledReason };
  if (libraries.length === 1) {
    const [library] = libraries;
    return {
      ...shared,
      key: "open",
      label: t("web.collections.actions.openInLibrary", { library: library!.name }),
      onSelect: () => onOpen(library!.id),
    };
  }
  return {
    ...shared,
    key: "open",
    label: t("web.collections.actions.openIn"),
    items: libraries.map((library) => ({
      key: `open-${library.id}`,
      label: library.name,
      icon: Eye,
      onSelect: () => onOpen(library.id),
    })),
  };
}

/**
 * Adding a collection as a Home row or a library page row: a server
 * collection on everyone's pages, or (`mine`) one on the viewer's own Home.
 */
export interface AddAsRow {
  /** The library pages offered, the collection's own libraries first. */
  libraries: ReadonlyArray<{ id: number; name: string }>;
  onAdd: (page: PageRef) => void;
  /** Why it can't be added now, shown under each item. */
  disabledReason?: string;
  /** The viewer's own Home ("Add to my Home…"). */
  mine?: boolean;
}

function addAsRowItems({ libraries, onAdd, disabledReason, mine }: AddAsRow): ActionMenuItem[] {
  const disabled = Boolean(disabledReason);
  const home: ActionMenuItem = {
    key: "add-home",
    label: mine ? addToMyHomeItem() : addToHome(),
    help: disabledReason ?? (mine ? addToMyHomeHelp() : addToHomeHelp()),
    icon: House,
    // Your own card's menu runs on from Edit and Sync now (spec §5.3).
    group: !mine,
    disabled,
    onSelect: () => onAdd({ kind: "home" }),
  };
  if (libraries.length === 0) return [home];
  const page = {
    key: "add-library",
    label: addToLibraryPage(),
    help: disabledReason ?? addToLibraryPageHelp(),
    icon: LibraryIcon,
    disabled,
  };
  const pick = (libraryId: number) => () => onAdd({ kind: "library", libraryId });
  return [
    home,
    libraries.length === 1
      ? { ...page, onSelect: pick(libraries[0]!.id) }
      : {
          ...page,
          items: libraries.map((library) => ({
            key: `add-library-${library.id}`,
            label: library.name,
            icon: LibraryIcon,
            onSelect: pick(library.id),
          })),
        },
  ];
}

/**
 * The ⋯ on a collection the viewer may change: Edit collection, Open in for a
 * server collection, Sync now for a synced list, Add to Home and Add to a
 * library page for a server collection (Add to my Home… for your own), the
 * sharing switch on a multi-profile account, and Delete…. Leave out a handler
 * and its item is left out. `placement="poster"` draws the trigger over a
 * card's artwork.
 */
export function CollectionActionsMenu({
  name,
  onEdit,
  openIn,
  sync,
  addRow,
  channel,
  share,
  onAllowForProfiles,
  onDelete,
  triggerRef,
  placement = "poster",
}: {
  name: string;
  onEdit: () => void;
  openIn?: OpenInLibraries;
  sync?: { onSync: () => void; syncing: boolean };
  addRow?: AddAsRow;
  channel?: CollectionChannelAction;
  share?: { shared: boolean; onChange: (shared: boolean) => void; disabled?: boolean };
  /** Opens "Allow for…" for the household's limited profiles; primary profile only. */
  onAllowForProfiles?: () => void;
  onDelete: () => void;
  triggerRef?: Ref<HTMLButtonElement>;
  placement?: "poster" | "row";
}) {
  const t = useT();
  const items: ActionMenuItem[] = [
    {
      key: "edit",
      label: t("web.collections.admin.editCollection"),
      icon: Pencil,
      onSelect: onEdit,
    },
  ];
  if (openIn && openIn.libraries.length > 0) items.push(openInItem(t, openIn));
  if (sync) {
    items.push({
      key: "sync",
      label: sync.syncing ? t("web.collections.actions.syncing") : syncNow(),
      icon: RefreshCw,
      disabled: sync.syncing,
      onSelect: sync.onSync,
    });
  }
  if (addRow) items.push(...addAsRowItems(addRow));
  if (channel) items.push(channel.item);
  if (share) {
    items.push({
      key: "share",
      label: showToOtherProfilesLabel(),
      help: showToOtherProfilesShortHelp(),
      icon: Users,
      group: true,
      checked: share.shared,
      disabled: share.disabled,
      onCheckedChange: share.onChange,
    });
  }
  if (onAllowForProfiles) {
    items.push({
      key: "allow-for-profiles",
      label: t("web.collections.actions.allowFor"),
      help: t("web.collections.actions.allowForHelp"),
      icon: ShieldCheck,
      group: !share,
      onSelect: onAllowForProfiles,
    });
  }
  items.push({
    key: "delete",
    label: t("web.collections.actions.delete"),
    icon: Trash2,
    destructive: true,
    group: true,
    onSelect: onDelete,
  });
  return (
    <ActionMenu
      label={t("web.collections.admin.moreFor", { name })}
      items={items}
      onOpenChange={channel?.onOpenChange}
      triggerRef={triggerRef}
      triggerClassName={
        placement === "poster"
          ? // Over a poster: a dark chip that stays readable on any artwork.
            `${POSTER_CHIP_SIZE} bg-black/55 text-white backdrop-blur-sm hover:bg-black/70 hover:text-white data-[state=open]:bg-black/80 data-[state=open]:text-white`
          : undefined
      }
    />
  );
}
