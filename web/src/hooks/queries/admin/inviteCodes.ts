import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  problemFieldDetail,
  readableErrorText,
  v2,
  V2ProblemError,
  type V2Result,
} from "@/api/v2/request";
import type {
  CreateInviteCodeRequest,
  UpdateInviteCodeRequest,
  TopUpInviteCodeRequest,
} from "@/api/types";
import { adminKeys } from "../keys";
import { toast } from "sonner";
import { t } from "@/i18n";
import { accessGroupsKey } from "./accessGroups";

export type InviteCode = V2Result<"GET /api/v2/admin/invite-codes">["items"][number];

const ADMIN_STALE_TIME = 30_000;

export function useAdminInviteCodes() {
  const query = useInfiniteQuery({
    queryKey: adminKeys.inviteCodes(),
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam }) =>
      v2("GET /api/v2/admin/invite-codes", { query: { limit: 50, cursor: pageParam } }),
    getNextPageParam: (page) => (page.page?.has_more ? page.page.next_cursor : undefined),
    staleTime: ADMIN_STALE_TIME,
  });
  return { ...query, data: query.data?.pages.flatMap((page) => page.items) };
}

/**
 * Whether this server lets a code name the access group its signups join.
 * `pending` means the first read is still running. `failed` means the server
 * has not answered yet and the last read failed; it stays set while a retry
 * runs, when React Query already reports loading.
 */
export function useInviteCodeGroupsSupport() {
  const { data, errorUpdateCount, isFetching, refetch } = useQuery({
    queryKey: adminKeys.inviteCodeCapabilities(),
    queryFn: () => v2("GET /api/v2/admin/invite-codes/capabilities"),
    staleTime: ADMIN_STALE_TIME,
  });
  return {
    supported: data?.access_group_assignment === true,
    pending: data === undefined && errorUpdateCount === 0,
    failed: data === undefined && errorUpdateCount > 0,
    retrying: isFetching,
    retry: () => void refetch(),
  };
}

/** The text for a refused save; a group that no longer exists is named as the cause. */
export function inviteCodeErrorText(error: unknown, fallback: string): string {
  const groupError =
    error instanceof V2ProblemError
      ? error.problem.errors?.find(({ location }) => location === "body.access_group_id")
      : undefined;
  return groupError ? problemFieldDetail(groupError) : readableErrorText(error, fallback);
}

export function useCreateInviteCode() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (body: CreateInviteCodeRequest & { code: string }) =>
      v2("POST /api/v2/admin/invite-codes", {
        body,
        retryAuthentication: false,
      }),
    onSuccess: () => {
      toast.success(t("web.admin.settings.hooks.inviteCodes.created"));
      queryClient.invalidateQueries({ queryKey: adminKeys.inviteCodes() });
    },
    onError: (err, body) => {
      toast.error(inviteCodeErrorText(err, t("web.admin.settings.hooks.inviteCodes.createFailed")));
      // The chosen group may be gone.
      if (body.access_group_id) void queryClient.invalidateQueries({ queryKey: accessGroupsKey() });
    },
  });
}

export function useUpdateInviteCode() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: ({ id, body }: { id: string; body: UpdateInviteCodeRequest }) =>
      v2("PUT /api/v2/admin/invite-codes/{id}", { path: { id }, body, retryAuthentication: false }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: adminKeys.inviteCodes() });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.settings.hooks.inviteCodes.updateFailed"),
      );
    },
  });
}

/** Moves later signups with a code to another group. The caller shows a refusal. */
export function useSetInviteCodeAccessGroup() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: ({ id, access_group_id }: { id: string; access_group_id: string | null }) =>
      v2("PUT /api/v2/admin/invite-codes/{id}", {
        path: { id },
        body: { access_group_id },
        retryAuthentication: false,
      }),
    onSuccess: () => {
      toast.success(t("web.admin.settings.inviteCodes.group.changed"));
    },
    onError: () => {
      // The chosen group may be gone.
      void queryClient.invalidateQueries({ queryKey: accessGroupsKey() });
    },
    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: adminKeys.inviteCodes() });
    },
  });
}

export function useTopUpInviteCode() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: ({ id, body }: { id: string; body: TopUpInviteCodeRequest }) =>
      v2("POST /api/v2/admin/invite-codes/{id}/top-up", {
        path: { id },
        body,
        retryAuthentication: false,
      }),
    onSuccess: () => {
      toast.success(t("web.admin.settings.hooks.inviteCodes.toppedUp"));
      queryClient.invalidateQueries({ queryKey: adminKeys.inviteCodes() });
    },
    onError: (err) => {
      toast.error(
        t("web.admin.settings.hooks.inviteCodes.topUpFailed", {
          detail:
            err instanceof Error
              ? err.message
              : t("web.admin.settings.hooks.inviteCodes.topUpUnconfirmed"),
        }),
      );
      void queryClient.invalidateQueries({ queryKey: adminKeys.inviteCodes() });
    },
  });
}

export function useDeleteInviteCode() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (id: string) =>
      v2("DELETE /api/v2/admin/invite-codes/{id}", { path: { id }, retryAuthentication: false }),
    onSuccess: () => {
      toast.success(t("web.admin.settings.hooks.inviteCodes.deleted"));
      queryClient.invalidateQueries({ queryKey: adminKeys.inviteCodes() });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.settings.hooks.inviteCodes.deleteFailed"),
      );
    },
  });
}
