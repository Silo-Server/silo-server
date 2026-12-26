import { createContext, useCallback, useEffect, useMemo, useRef } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";

import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { useMounted } from "@/hooks/useMounted";
import { setChannelVisibility, type VisibilityChange } from "@/api/v2/personalChannels";
import { v2ErrorText } from "@/api/v2/request";
import type { TVChannel } from "@/api/v2/tv";
import { reloadAfterOwnWrite, tvKeys, useTVProfileId } from "@/hooks/queries/tv";
import { useT } from "@/i18n";

/** The Live page is keyed by profile. Undo must stop working as soon as that page leaves. */
export function useGuideNotice() {
  const profile = useTVProfileId();
  const current = useRef<string | number | undefined>(undefined);
  const active = useMounted();
  const dismiss = useCallback(() => {
    if (current.current !== undefined) toast.dismiss(current.current);
    current.current = undefined;
  }, []);
  useEffect(() => dismiss, [dismiss, profile]);
  return useMemo(
    () => ({
      active,
      dismiss,
      show(id: string | number) {
        dismiss();
        current.current = id;
      },
    }),
    [dismiss, active],
  );
}

export function useRefreshChannels() {
  const client = useQueryClient();
  const profile = useTVProfileId();
  return useCallback(
    () =>
      Promise.all([
        reloadAfterOwnWrite(client, profile),
        client.invalidateQueries({ queryKey: tvKeys.capabilities(profile) }),
      ]),
    [client, profile],
  );
}

export const ChannelActionsContext = createContext<{
  edit?: (id: string) => void;
  visibility?: ReturnType<typeof useChannelVisibility>;
}>({});

export function useChannelVisibility(notice: ReturnType<typeof useGuideNotice>) {
  const t = useT();
  const profile = useTVProfileId();
  const refresh = useRefreshChannels();
  const { mutate, isPending } = useMutation({
    mutationFn: ({
      authority,
      change,
    }: {
      authority: ProfileRequestContextSnapshot;
      change: VisibilityChange;
    }) => setChannelVisibility(authority, change),
    gcTime: 0,
    retry: false,
    networkMode: "always",
    // Reconcile a lost response or a stale precondition before accepting another change.
    onSettled: (_data, _error, { authority }) =>
      isCapturedProfileAuthorityActive(authority) ? refresh() : undefined,
    onError: (error, { authority }) => {
      if (notice.active.current && isCapturedProfileAuthorityActive(authority))
        notice.show(toast.error(v2ErrorText(error, t("web.tv.personal.saveFailed"))));
    },
  });
  return useMemo(
    () => ({
      pending: isPending,
      set(change: VisibilityChange) {
        const authority = captureProfileRequestContext();
        if (!authority || authority.profileId !== profile) return;
        notice.dismiss();
        mutate({ authority, change });
      },
      hide(channel: TVChannel) {
        const authority = captureProfileRequestContext();
        if (!authority || authority.profileId !== profile) return;
        notice.dismiss();
        mutate(
          { authority, change: { channelId: channel.id, hidden: true } },
          {
            onSuccess: (mark) => {
              if (!notice.active.current || !isCapturedProfileAuthorityActive(authority)) return;
              notice.show(
                toast.success(t("web.tv.collections.hiddenToast", { name: channel.name }), {
                  duration: 10_000,
                  description: t("web.tv.personal.hiddenHint"),
                  action: mark
                    ? {
                        label: t("web.tv.collections.undo"),
                        onClick: () => {
                          if (notice.active.current && isCapturedProfileAuthorityActive(authority))
                            mutate({
                              authority,
                              change: { channelId: channel.id, hidden: false, undo: mark },
                            });
                        },
                      }
                    : undefined,
                }),
              );
            },
          },
        );
      },
    }),
    [isPending, mutate, notice, profile, t],
  );
}
