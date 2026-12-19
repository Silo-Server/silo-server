import { useMemo } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { captureProfileRequestContext, StaleApiRequestContextError } from "@/api/client";
import {
  createOnboardingWriter,
  listOnboardingTasks,
  readCompactOnboardingFlow,
  readOnboardingCapabilities,
  readOnboardingFlow,
  readOnboardingState,
  requireOnboardingAuthority,
  writeOnboardingTask,
  type OnboardingProgressInput,
  type OnboardingTask,
  type OnboardingTaskState,
} from "@/api/v2/onboarding";

function useOnboardingContext() {
  const context = captureProfileRequestContext();
  const scope = [
    "onboarding",
    context?.serverOrigin,
    context?.authContextVersion,
    context?.profileId,
    context?.profileToken,
  ] as const;
  return { context, scope };
}
export function useOnboardingState(options?: { enabled?: boolean }) {
  const { context, scope } = useOnboardingContext();
  return useQuery({
    queryKey: [...scope, "state"],
    queryFn: async () => {
      if (!context) throw new StaleApiRequestContextError();
      return (await readOnboardingState(context)).state;
    },
    enabled: !!context && (options?.enabled ?? true),
    staleTime: 5 * 60 * 1000,
  });
}
export function useOnboardingFlow(options?: { enabled?: boolean }) {
  const { context, scope } = useOnboardingContext();
  return useQuery({
    queryKey: [...scope, "flow"],
    queryFn: () => {
      if (!context) throw new StaleApiRequestContextError();
      return readOnboardingFlow(context);
    },
    enabled: !!context && (options?.enabled ?? true),
    staleTime: 5 * 60 * 1000,
  });
}
export function useOnboardingProgress() {
  const queryClient = useQueryClient();
  const { context, scope } = useOnboardingContext();
  const writer = useMemo(
    () => (context ? createOnboardingWriter(context) : null),
    // eslint-disable-next-line react-hooks/exhaustive-deps -- token refresh preserves authority; account/profile changes start a new sequence
    [context?.serverOrigin, context?.authContextVersion, context?.profileId, context?.profileToken],
  );
  return useMutation({
    retry: false,
    mutationFn: (body: OnboardingProgressInput) => {
      if (!writer) throw new StaleApiRequestContextError();
      return writer(body);
    },
    onSuccess: (state) => {
      if (!context) return;
      requireOnboardingAuthority(context);
      queryClient.setQueryData([...scope, "state"], state);
    },
  });
}

/** What this server's onboarding supports. A missing flag means "not here". */
export function useOnboardingCapabilities(options?: { enabled?: boolean }) {
  const { context, scope } = useOnboardingContext();
  return useQuery({
    queryKey: [...scope, "capabilities"],
    queryFn: () => {
      if (!context) throw new StaleApiRequestContextError();
      return readOnboardingCapabilities(context);
    },
    enabled: !!context && (options?.enabled ?? true),
    staleTime: 30 * 60 * 1000,
    // An older server may not answer; asking again on every mount won't change that.
    retry: false,
    retryOnMount: false,
  });
}

export function useCompactOnboardingFlow(options?: { enabled?: boolean }) {
  const { context, scope } = useOnboardingContext();
  return useQuery({
    queryKey: [...scope, "compact-flow"],
    queryFn: () => {
      if (!context) throw new StaleApiRequestContextError();
      return readCompactOnboardingFlow(context);
    },
    enabled: !!context && (options?.enabled ?? true),
    staleTime: 5 * 60 * 1000,
  });
}

export function useOnboardingTasks(options?: { enabled?: boolean }) {
  const { context, scope } = useOnboardingContext();
  return useQuery({
    queryKey: [...scope, "tasks"],
    queryFn: () => {
      if (!context) throw new StaleApiRequestContextError();
      return listOnboardingTasks(context);
    },
    enabled: !!context && (options?.enabled ?? true),
    staleTime: 5 * 60 * 1000,
  });
}

/** Writes a task and keeps the cached list in step with what the server stored. */
export function useWriteOnboardingTask() {
  const queryClient = useQueryClient();
  const { context, scope } = useOnboardingContext();
  return useMutation({
    mutationFn: ({ id, state }: { id: string; state: OnboardingTaskState }) => {
      if (!context) throw new StaleApiRequestContextError();
      return writeOnboardingTask(context, id, state);
    },
    onSuccess: (task) => {
      queryClient.setQueryData<OnboardingTask[]>([...scope, "tasks"], (tasks) => [
        // A tip has a row per surface; every other task has one row.
        ...(tasks ?? []).filter(
          (t) => !(t.id === task.id && (!t.id.startsWith("tip.") || t.surface === task.surface)),
        ),
        task,
      ]);
    },
  });
}
