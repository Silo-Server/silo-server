import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";

import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { withETag } from "@/api/v2/etag";
import { v2, type V2Body, type V2Result } from "@/api/v2/request";
import { t, type MessageKey } from "@/i18n";

import { adminKeys, settingsKeys } from "../keys";

export type AdminCustomOverlay = V2Result<"GET /api/v2/admin/overlays">["items"][number];
export type AdminCustomOverlayPatch = V2Body<"PATCH /api/v2/admin/overlays/{slug}">;

type OverlayIntent<T> = T & { authority: ProfileRequestContextSnapshot | null };

function authorityActive(intent: { authority: ProfileRequestContextSnapshot | null }): boolean {
  return intent.authority !== null && isCapturedProfileAuthorityActive(intent.authority);
}

async function resolveOverlayEtag(
  slug: string,
  etag: string | undefined,
  authority: ProfileRequestContextSnapshot | null,
): Promise<string> {
  if (etag) return etag;
  const res = await withETag("GET /api/v2/admin/overlays/{slug}", {
    path: { slug },
    profileContext: authority ?? undefined,
  });
  return res.etag;
}

function useOverlayMutation<TInput, TResult>(options: {
  run: (intent: OverlayIntent<TInput>) => Promise<TResult>;
  fallbackError: MessageKey;
  invalidateOverlayConfig?: boolean;
  refetchOnError?: boolean;
  /** Runs on success, before the list refetch. */
  onResult?: (result: TResult) => void;
}) {
  const queryClient = useQueryClient();
  const mutation = useMutation({
    retry: false,
    mutationFn: async (intent: OverlayIntent<TInput>) => {
      if (!authorityActive(intent)) throw new StaleApiRequestContextError();
      return options.run(intent);
    },
    onSuccess: (result, intent) => {
      if (!authorityActive(intent)) return;
      options.onResult?.(result);
      void queryClient.invalidateQueries({ queryKey: adminKeys.customOverlays() });
      if (options.invalidateOverlayConfig) {
        void queryClient.invalidateQueries({ queryKey: settingsKeys.overlayConfig() });
      }
    },
    onError: (err, intent) => {
      if (!authorityActive(intent)) return;
      if (options.refetchOnError) {
        void queryClient.invalidateQueries({ queryKey: adminKeys.customOverlays() });
      }
      toast.error(err instanceof Error ? err.message : t(options.fallbackError));
    },
  });
  return {
    ...mutation,
    mutate: (input: TInput, callbacks?: { onSuccess?: () => void; onError?: () => void }) =>
      mutation.mutate(
        { ...input, authority: captureProfileRequestContext() },
        callbacks
          ? {
              onSuccess: callbacks.onSuccess ? () => callbacks.onSuccess?.() : undefined,
              onError: callbacks.onError ? () => callbacks.onError?.() : undefined,
            }
          : undefined,
      ),
  };
}

export function useAdminCustomOverlays(enabled = true) {
  return useQuery({
    queryKey: adminKeys.customOverlays(),
    queryFn: async () => (await v2("GET /api/v2/admin/overlays")).items,
    refetchInterval: (query) =>
      query.state.data?.some((ov) => ov.refresh_pending) ? 3_000 : false,
    enabled,
  });
}

export function useAdminOverlayCapabilities(enabled = true) {
  return useQuery({
    queryKey: adminKeys.customOverlayCapabilities(),
    queryFn: () => v2("GET /api/v2/admin/overlays/capabilities"),
    staleTime: 60_000,
    enabled,
  });
}

export function useUpdateCustomOverlay() {
  const queryClient = useQueryClient();
  return useOverlayMutation<
    { slug: string; etag?: string; patch: AdminCustomOverlayPatch },
    AdminCustomOverlay
  >({
    invalidateOverlayConfig: true,
    refetchOnError: true,
    // The response carries the new etag, so the next edit is guarded by it
    // even before the list refetch returns.
    onResult: (updated) =>
      queryClient.setQueryData<AdminCustomOverlay[]>(adminKeys.customOverlays(), (prev) =>
        prev?.map((ov) => (ov.slug === updated.slug ? updated : ov)),
      ),
    fallbackError: "web.admin.settings.appearance.customOverlays.error.updateFailed",
    run: async (intent) => {
      const etag = await resolveOverlayEtag(intent.slug, intent.etag, intent.authority);
      return v2("PATCH /api/v2/admin/overlays/{slug}", {
        path: { slug: intent.slug },
        headers: { "If-Match": etag },
        body: intent.patch,
        profileContext: intent.authority ?? undefined,
        retryAuthentication: false,
      });
    },
  });
}

export function useDeleteCustomOverlay() {
  const m = useOverlayMutation<{ slug: string; etag?: string }, void>({
    invalidateOverlayConfig: true,
    refetchOnError: true,
    fallbackError: "web.admin.settings.appearance.customOverlays.error.deleteFailed",
    run: async (intent) => {
      const etag = await resolveOverlayEtag(intent.slug, intent.etag, intent.authority);
      await v2("DELETE /api/v2/admin/overlays/{slug}", {
        path: { slug: intent.slug },
        headers: { "If-Match": etag },
        profileContext: intent.authority ?? undefined,
        retryAuthentication: false,
      });
    },
  });
  return {
    ...m,
    mutate: (
      slug: string,
      options?: { etag?: string; onSuccess?: () => void; onError?: () => void },
    ) =>
      m.mutate(
        { slug, etag: options?.etag },
        { onSuccess: options?.onSuccess, onError: options?.onError },
      ),
  };
}

export function useRefreshCustomOverlay() {
  const m = useOverlayMutation<{ slug: string }, AdminCustomOverlay>({
    fallbackError: "web.admin.settings.appearance.customOverlays.error.refreshFailed",
    run: (intent) =>
      v2("POST /api/v2/admin/overlays/{slug}/refresh", {
        path: { slug: intent.slug },
        profileContext: intent.authority ?? undefined,
        retryAuthentication: false,
      }),
  });
  return {
    ...m,
    mutate: (slug: string) => m.mutate({ slug }),
  };
}
