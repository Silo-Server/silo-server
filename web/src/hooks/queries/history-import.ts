import { importStartOptions } from "@/hooks/queries/history-import-start";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import type {
  CreateHistoryImportRunRequest,
  EmbyConnectLoginRequest,
  EmbyConnectLoginResponse,
  PlexPinResponse,
} from "@/api/types";
import { v2, V2ProblemError, type V2Body } from "@/api/v2/request";
import { historyImportKeys } from "./keys";
import { toast } from "sonner";
import { t } from "@/i18n";
import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";

export {
  historyImportRunFromV2,
  historyImportSourceFromV2,
  type PersonalImportRun,
} from "@/api/v2/historyImportTypes";
import {
  latestImportRun,
  historyImportRunFromV2,
  historyImportSourceFromV2,
} from "@/api/v2/historyImportTypes";
import type { PersonalImportRun } from "@/api/v2/historyImportTypes";
function importContext() {
  const context = captureProfileRequestContext();
  if (!context) throw new StaleApiRequestContextError();
  return context;
}
function checkImportContext(context: ProfileRequestContextSnapshot) {
  if (!isCapturedProfileAuthorityActive(context)) throw new StaleApiRequestContextError();
}
function importScope() {
  const c = captureProfileRequestContext();
  return c ? `${c.serverOrigin}:${c.authContextVersion}:${c.profileId}` : "unavailable";
}
function runHeaders() {
  let location: string | undefined;
  let retryAfterMs = 5000;
  return {
    onResponse: (r: Response) => {
      location = r.headers.get("Location") ?? undefined;
      const seconds = Number(r.headers.get("Retry-After"));
      if (Number.isFinite(seconds) && seconds > 0) retryAfterMs = seconds * 1000;
    },
    metadata: () => ({ location, retryAfterMs }),
  };
}
function runLocation(id: string) {
  return `/api/v2/history-imports/runs/${encodeURIComponent(id)}`;
}

const STALE_TIME = 15_000;

function createRunBodyToV2(
  body: CreateHistoryImportRunRequest,
): V2Body<"POST /api/v2/history-imports/runs"> {
  const { source_id, ...rest } = body;
  return {
    ...rest,
    source: body.source as "emby" | "jellyfin" | "plex",
    ...(source_id !== undefined ? { source_id: String(source_id) } : {}),
  };
}

export function useHistoryImportSources(enabled = true) {
  return useQuery({
    queryKey: historyImportKeys.sources(),
    queryFn: () =>
      v2("GET /api/v2/history-imports/sources").then((d) => d.items.map(historyImportSourceFromV2)),
    enabled,
    staleTime: STALE_TIME,
  });
}

/**
 * Whether the server races `plex_base_urls`. A server without it rejects the
 * member, so the request leaves it out until this confirms support.
 */
export function useHistoryImportCapability() {
  return useQuery({
    queryKey: historyImportKeys.capability(),
    queryFn: () => v2("GET /api/v2/history-imports/capability"),
    staleTime: STALE_TIME,
    retry: false,
  });
}

/**
 * What this person may import from under the server's personal import
 * policy. Read only when the capability advertises it: an older server
 * enforces no policy and lacks the operation.
 */
export function useHistoryImportPolicy(enabled: boolean) {
  return useQuery({
    queryKey: [...historyImportKeys.policy(), importScope()],
    queryFn: () => v2("GET /api/v2/history-imports/policy"),
    enabled,
    staleTime: STALE_TIME,
    retry: false,
  });
}

export function useHistoryImportRuns(limit = 10) {
  const scope = importScope();
  const client = useQueryClient();
  const queryKey = [...historyImportKeys.runs(limit), scope];
  return useQuery({
    queryKey,
    queryFn: async () => {
      if (scope !== importScope()) throw new StaleApiRequestContextError();
      const profileContext = importContext();
      const previous = client.getQueryData<PersonalImportRun[]>(queryKey);
      const result = await v2("GET /api/v2/history-imports/runs", {
        query: { limit },
        profileContext,
      });
      checkImportContext(profileContext);
      const current = client.getQueryData<PersonalImportRun[]>(queryKey);
      const byId = new Map(current?.map((run) => [run.id, run]));
      return result.items.map((run) =>
        latestImportRun(
          byId.get(run.id),
          historyImportRunFromV2(run),
          previous?.find((item) => item.id === run.id),
        ),
      );
    },
    retry: false,
    staleTime: 5_000,
  });
}

export function useHistoryImportRun(id?: string) {
  const client = useQueryClient();
  const scope = importScope();
  const queryKey = [...historyImportKeys.run(id), scope];
  return useQuery({
    queryKey,
    // The list already identified this run. Accept events during its first GET.
    initialData: () =>
      client
        .getQueryData<PersonalImportRun[]>([...historyImportKeys.runs(), scope])
        ?.find((run) => run.id === id),
    initialDataUpdatedAt: 0,
    queryFn: async () => {
      if (scope !== importScope()) throw new StaleApiRequestContextError();
      const profileContext = importContext();
      const previous = client.getQueryData<PersonalImportRun>(queryKey);
      if (previous?.location && previous.location !== runLocation(id!))
        throw new Error(t("web.common.toast.historyImport.unexpectedLocation"));
      const h = runHeaders();
      const run = await v2("GET /api/v2/history-imports/runs/{id}", {
        path: { id: id! },
        profileContext,
        onResponse: h.onResponse,
      });
      checkImportContext(profileContext);
      const metadata = h.metadata();
      if (metadata.location && metadata.location !== runLocation(id!))
        throw new Error(t("web.common.toast.historyImport.unexpectedLocation"));
      const latest = latestImportRun(
        client.getQueryData<PersonalImportRun>(queryKey),
        historyImportRunFromV2(run),
        previous,
      );
      return { ...latest, ...metadata, location: runLocation(id!) };
    },
    enabled: !!id,
    retry: false,
    refetchInterval: (query) =>
      query.state.error || query.state.data?.terminal
        ? false
        : (query.state.data?.retryAfterMs ?? 5000),
  });
}

export function useLoginEmbyConnect() {
  return useMutation({
    mutationFn: (body: EmbyConnectLoginRequest): Promise<EmbyConnectLoginResponse> =>
      v2("POST /api/v2/history-imports/emby-connect/login", { body }),
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.common.toast.historyImport.embyConnectFailed"),
      );
    },
  });
}

export function useCreatePlexPin() {
  return useMutation({
    mutationFn: (): Promise<PlexPinResponse> => v2("POST /api/v2/history-imports/plex/auth/pin"),
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.common.toast.historyImport.plexSignInFailed"),
      );
    },
  });
}

export function useCreateHistoryImportRun() {
  const queryClient = useQueryClient();
  const scope = importScope();
  return useMutation({
    ...importStartOptions(scope),
    retry: false,
    mutationFn: async (body: CreateHistoryImportRunRequest) => {
      if (scope !== importScope()) throw new StaleApiRequestContextError();
      const profileContext = importContext();
      const h = runHeaders();
      const run = await v2("POST /api/v2/history-imports/runs", {
        body: createRunBodyToV2(body),
        profileContext,
        onResponse: h.onResponse,
      }).catch((error: unknown) => {
        if (error instanceof V2ProblemError || error instanceof StaleApiRequestContextError)
          throw error;
        throw new Error(t("web.common.toast.historyImport.acceptanceUnconfirmed"));
      });
      checkImportContext(profileContext);
      const metadata = h.metadata();
      if (metadata.location !== runLocation(run.id))
        throw new Error(t("web.common.toast.historyImport.acceptanceUnconfirmed"));
      return { ...historyImportRunFromV2(run), ...metadata };
    },
    onSuccess: (response, _, start) => {
      const run = start.reconcile(response);
      if (scope !== importScope()) return;
      queryClient.setQueryData<PersonalImportRun>(
        [...historyImportKeys.run(run.id), scope],
        (current) => ({
          ...latestImportRun(current, run),
          location: run.location,
          retryAfterMs: current?.retryAfterMs ?? run.retryAfterMs,
        }),
      );
      toast.success(t("web.common.toast.historyImport.queued"));
      queryClient.invalidateQueries({ queryKey: historyImportKeys.runs() });
    },
    onError: () => {
      queryClient.invalidateQueries({ queryKey: historyImportKeys.runs() });
    },
  });
}
