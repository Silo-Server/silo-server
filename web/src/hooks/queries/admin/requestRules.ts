import { useMutation, useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import type { RequestSystemRef } from "@/api/adminRequestSystem";
import {
  createRequestRule,
  deleteRequestRule,
  getRequestRule,
  listRequestRules,
  previewRequestRules,
  reorderRequestRules,
  updateRequestRule,
  type RequestRule,
  type RequestRuleBody,
  type RequestRuleList,
} from "@/api/requestRules";
import { t, type MessageKey } from "@/i18n";
import { adminKeys } from "../keys";
import { REQUESTS_STALE_TIME } from "../useRequests";
import { problemFieldDetail, V2ProblemError } from "@/api/v2/request";

function systemName(system: RequestSystemRef): string {
  return `${system.plugin_id}/${system.capability_id}`;
}

export function useRequestRules(system: RequestSystemRef) {
  return useQuery({
    queryKey: adminKeys.requestRules(systemName(system)),
    queryFn: listRequestRules,
    staleTime: REQUESTS_STALE_TIME,
    retry: false,
  });
}

/** One rule as it is now, for an editor. The list has no validator to save with. */
export function useRequestRule(id: string) {
  return useQuery({
    queryKey: adminKeys.requestRule(id),
    queryFn: () => getRequestRule(id),
    // An editor starts from the newest version and keeps it until it saves.
    gcTime: 0,
    staleTime: Infinity,
    refetchOnWindowFocus: false,
    retry: false,
  });
}

/** What the saved rules make of a title for one account, or for nobody in particular. */
export function useRequestRulePreview(
  mediaType: string,
  tmdbId: number,
  requesterUserId: number | undefined,
) {
  return useQuery({
    queryKey: adminKeys.requestRulePreview(mediaType, tmdbId, requesterUserId),
    queryFn: () => previewRequestRules(mediaType, tmdbId, requesterUserId),
    staleTime: REQUESTS_STALE_TIME,
    retry: false,
  });
}

// The promise is returned so a change stays pending until the list is fresh: an
// order or a switch computed from the old list would undo the change.
function refreshRules(queryClient: QueryClient) {
  void queryClient.invalidateQueries({ queryKey: adminKeys.requestRulePreviews() });
  return queryClient.invalidateQueries({ queryKey: adminKeys.requestRuleLists() });
}

interface RuleSave {
  /** The rule to replace; without it, one is added for the media type. */
  rule?: Pick<RequestRule, "id" | "etag">;
  mediaType: string;
  body: RequestRuleBody;
}

/** Saves a rule for the editor, which shows what is wrong with its fields itself. */
export function useSaveRequestRule() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: ({ rule, mediaType, body }: RuleSave) =>
      rule ? updateRequestRule(rule, body) : createRequestRule(mediaType, body),
    onSuccess: (_saved, { rule }) => {
      toast.success(
        t(rule ? "web.admin.requests.toast.ruleSaved" : "web.admin.requests.toast.ruleAdded"),
      );
    },
    onError: (error, { rule }) => {
      const failed: MessageKey = rule
        ? "web.admin.requests.toast.ruleSaveFailed"
        : "web.admin.requests.toast.ruleAddFailed";
      ruleMutationError(error, t(failed), true);
    },
    onSettled: () => refreshRules(queryClient),
  });
}

/** Turns a rule on or off, whatever else it says by now. */
export function useToggleRequestRule() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: async ({ id, enabled }: { id: string; enabled: boolean }) => {
      const rule = await getRequestRule(id);
      return updateRequestRule(rule, { ...rule, enabled });
    },
    onSuccess: () => {
      toast.success(t("web.admin.requests.toast.ruleSaved"));
    },
    onError: (error) => {
      ruleMutationError(error, t("web.admin.requests.toast.ruleSaveFailed"));
    },
    onSettled: () => refreshRules(queryClient),
  });
}

export function useDeleteRequestRule() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: async (id: string) => deleteRequestRule(await getRequestRule(id)),
    onSuccess: () => {
      toast.success(t("web.admin.requests.toast.ruleDeleted"));
    },
    onError: (error) => {
      ruleMutationError(error, t("web.admin.requests.toast.ruleDeleteFailed"));
    },
    onSettled: () => refreshRules(queryClient),
  });
}

export function useReorderRequestRules(system: RequestSystemRef) {
  const queryClient = useQueryClient();
  const queryKey = adminKeys.requestRules(systemName(system));
  return useMutation({
    retry: false,
    mutationFn: ({ mediaType, ids }: { mediaType: string; ids: string[] }) =>
      reorderRequestRules(mediaType, ids),
    // A dropped rule stays where it was put; a refusal puts it back.
    onMutate: async ({ mediaType, ids }) => {
      await queryClient.cancelQueries({ queryKey });
      const previous = queryClient.getQueryData<RequestRuleList>(queryKey);
      if (previous) {
        const others = previous.rules.filter((rule) => rule.media_type !== mediaType);
        const ordered = ids.flatMap((id) => previous.rules.filter((rule) => rule.id === id));
        queryClient.setQueryData<RequestRuleList>(queryKey, {
          ...previous,
          rules: [...others, ...ordered],
        });
      }
      return { previous };
    },
    onError: (error, _change, context) => {
      if (context?.previous) queryClient.setQueryData(queryKey, context.previous);
      ruleMutationError(error, t("web.admin.requests.toast.reorderFailed"));
    },
    onSettled: () => refreshRules(queryClient),
  });
}

/** A problem in one line: its detail and every field error it carries. */
function problemMessage(err: unknown, fallback: string): string {
  if (!(err instanceof Error)) return fallback;
  if (!(err instanceof V2ProblemError)) return err.message;
  const details = [err.message, ...(err.problem.errors ?? []).map(problemFieldDetail)];
  return [...new Set(details.filter(Boolean))].join(" ");
}

/**
 * Toasts a failed rule write. A caller that shows validation errors beside
 * its fields passes `inline`; anyone else (a toggle, a reorder) would
 * otherwise fail without a word.
 */
function ruleMutationError(err: unknown, fallback: string, inline = false) {
  if (inline && err instanceof V2ProblemError && err.problemType === "validation_failed") return;
  toast.error(problemMessage(err, fallback));
}
