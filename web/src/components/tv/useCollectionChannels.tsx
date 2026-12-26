import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Tv } from "lucide-react";
import { toast } from "sonner";

import { captureProfileRequestContext, StaleApiRequestContextError } from "@/api/client";
import { personalOptions } from "@/api/v2/personalChannelEditor";
import type { ActionMenuAction } from "@/components/calm/ActionMenu";
import { useLiveTVAvailable, useTVProfileId } from "@/hooks/queries/tv";
import { useT } from "@/i18n";
import { LazyPersonalChannelDialog } from "./LazyPersonalChannelDialog";
import type { ChannelSeed } from "./personalChannelDraft";
import { useGuideNotice, useRefreshChannels } from "./useChannelActions";

export interface CollectionChannelAction {
  item: ActionMenuAction;
  onOpenChange: (open: boolean) => void;
}

export type OfferChannel = (seed: ChannelSeed) => CollectionChannelAction | undefined;

/** Ask the viewer's source picker about just the open menu, never every poster on the wall. */
export function useCollectionChannels() {
  const t = useT();
  const profile = useTVProfileId();
  const { personal } = useLiveTVAvailable();
  const refresh = useRefreshChannels();
  const notice = useGuideNotice();
  const [menu, setMenu] = useState<ChannelSeed>();
  const [editing, setEditing] = useState<ChannelSeed>();
  const [owner, setOwner] = useState(profile);
  if (owner !== profile) {
    setOwner(profile);
    setMenu(undefined);
    setEditing(undefined);
  }
  const enabled = personal?.can_create === true;
  const kind = menu?.personal ? "personal_collection" : "library_collection";
  const option = useQuery({
    queryKey: ["tv", profile, "personalOptions", kind, "picked", menu?.id],
    queryFn: async ({ signal }) => {
      const authority = captureProfileRequestContext();
      if (!authority || authority.profileId !== profile) throw new StaleApiRequestContextError();
      const result = await personalOptions(authority, { kind, q: menu!.id, limit: 1 }, signal);
      return result.items.find((item) => item.id === menu!.id) ?? null;
    },
    enabled: enabled && !!menu && profile === owner,
    retry: false,
    gcTime: 0,
  });
  const offer: OfferChannel = (seed) => {
    if (!enabled) return undefined;
    const open = menu?.id === seed.id && menu.personal === seed.personal;
    return {
      item: {
        key: "make-channel",
        label: t("web.tv.personal.make"),
        icon: Tv,
        disabled: !open || !option.data,
        help:
          open && !option.data
            ? t(
                option.isPending
                  ? "common.loading"
                  : option.isError
                    ? "web.tv.personal.optionsFailed"
                    : "web.tv.personal.sourceUnavailable",
              )
            : undefined,
        onSelect: () => setEditing(seed),
      },
      onOpenChange: (show) => setMenu(show ? seed : undefined),
    };
  };
  return {
    offer,
    dialog: editing && owner === profile && (
      <LazyPersonalChannelDialog
        key={profile}
        collection={editing}
        onClose={() => setEditing(undefined)}
        onSaved={() => {
          if (!notice.active.current) return;
          setEditing(undefined);
          void refresh();
          notice.show(toast.success(t("web.tv.personal.saved")));
        }}
      />
    ),
  };
}
