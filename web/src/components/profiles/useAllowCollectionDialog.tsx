import type { CollectionChannelAction } from "@/components/tv/useCollectionChannels";
import { useState, type ReactNode } from "react";
import { ShieldCheck } from "lucide-react";
import type { Collection } from "@/api/types";
import { ActionMenu, type ActionMenuItem } from "@/components/calm/ActionMenu";
import { POSTER_CHIP_SIZE } from "@/components/collections/posterChip";
import AllowCollectionDialog from "@/components/profiles/AllowCollectionDialog";
import {
  useCanManageServerCollectionAllowances,
  useCanManageTitleAllowances,
} from "@/hooks/queries/titleAllowances";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useT } from "@/i18n";

/**
 * The "Allow for…" action for personal collections: `openFor` is undefined when
 * the profile cannot manage allowances (so the menu leaves the action out), and
 * `dialog` renders the dialog for the last collection chosen. Only a manual
 * collection created by the acting primary profile can be allowed live; others
 * offer a one-time title copy. A closing dialog keeps its collection while it
 * animates out.
 */
export function useAllowCollectionDialog(enabled: boolean): {
  openFor?: (collection: Collection) => void;
  dialog: ReactNode;
} {
  const canAllow = useCanManageTitleAllowances(enabled);
  const { profile: activeProfile } = useCurrentProfile();
  const [state, setState] = useState<{ open: boolean; collection?: Collection }>({ open: false });
  const dialog = state.collection ? (
    <AllowCollectionDialog
      open={state.open}
      onOpenChange={(open) => setState((current) => ({ ...current, open }))}
      collectionId={state.collection.id}
      collectionName={state.collection.name}
      live={
        state.collection.collection_type === "manual" &&
        (!state.collection.creator_profile_id ||
          state.collection.creator_profile_id === activeProfile?.id)
      }
    />
  ) : null;
  return {
    openFor: canAllow ? (collection) => setState({ open: true, collection }) : undefined,
    dialog,
  };
}

export interface ServerCollectionTarget {
  id: string;
  title: string;
}

/**
 * The "Allow for…" action for visible server collections: `openFor` is
 * undefined when the acting profile cannot allow server collections for
 * limited profiles, and `dialog` renders the live allowance dialog.
 */
export function useAllowServerCollectionDialog(enabled = true): {
  openFor?: (collection: ServerCollectionTarget) => void;
  dialog: ReactNode;
} {
  const canAllow = useCanManageServerCollectionAllowances(enabled);
  const [state, setState] = useState<{ open: boolean; collection?: ServerCollectionTarget }>({
    open: false,
  });
  const dialog = state.collection ? (
    <AllowCollectionDialog
      open={state.open}
      onOpenChange={(open) => setState((current) => ({ ...current, open }))}
      collectionId={state.collection.id}
      collectionName={state.collection.title}
      live
      scope="server"
    />
  ) : null;
  return {
    openFor: canAllow ? (collection) => setState({ open: true, collection }) : undefined,
    dialog,
  };
}

/** The viewer's actions on a library collection card. */
export function CollectionAllowMenu({
  name,
  onAllow,
  channel,
}: {
  name: string;
  onAllow?: () => void;
  channel?: CollectionChannelAction;
}) {
  const t = useT();
  const items: ActionMenuItem[] = [];
  if (channel) items.push(channel.item);
  if (onAllow)
    items.push({
      key: "allow-for-profiles",
      label: t("web.collections.actions.allowFor"),
      help: t("web.collections.actions.allowForHelp"),
      icon: ShieldCheck,
      onSelect: onAllow,
    });
  if (!items.length) return null;
  return (
    <ActionMenu
      label={t("web.collections.admin.moreFor", { name })}
      items={items}
      onOpenChange={channel?.onOpenChange}
      triggerClassName={`${POSTER_CHIP_SIZE} pointer-reveal bg-black/55 text-white backdrop-blur-sm group-focus-within/card:opacity-100 group-hover/card:opacity-100 hover:bg-black/70 hover:text-white data-[state=open]:bg-black/80 data-[state=open]:text-white data-[state=open]:opacity-100`}
    />
  );
}
