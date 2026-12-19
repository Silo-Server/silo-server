import { useCallback, useMemo } from "react";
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
    // The sheet shows the profile's current choices, which settings writes
    // anywhere can change: never serve a cached copy as fresh.
    staleTime: 0,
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

const TASK_RANK: Record<OnboardingTaskState, number> = { deferred: 1, dismissed: 2, answered: 3 };

/** A tip has a row per surface; every other task has one row. */
function sameTaskSlot(a: OnboardingTask, b: OnboardingTask): boolean {
  return a.id === b.id && (!a.id.startsWith("tip.") || a.surface === b.surface);
}

/**
 * Merges a stored task into the complete list, the way the server orders
 * states: a weaker answer (one that arrived late) never replaces a stronger
 * one.
 */
export function mergeOnboardingTask(
  tasks: OnboardingTask[],
  task: OnboardingTask,
): OnboardingTask[] {
  const index = tasks.findIndex((t) => sameTaskSlot(t, task));
  if (index < 0) return [...tasks, task];
  if (TASK_RANK[task.state] < TASK_RANK[tasks[index]!.state]) return tasks;
  return tasks.map((t, i) => (i === index ? task : t));
}

/**
 * Writes a task and keeps the cached list in step with what the server
 * stored. Without a complete list in the cache (a Settings page opened
 * directly), it invalidates instead, so the next read fetches every task
 * rather than trusting a list of one. A list read already on its way is
 * cancelled and read again, so its older answer can't replace the write.
 */
export function useWriteOnboardingTask() {
  const queryClient = useQueryClient();
  const { context, scope } = useOnboardingContext();
  return useMutation({
    mutationFn: ({ id, state }: { id: string; state: OnboardingTaskState }) => {
      if (!context) throw new StaleApiRequestContextError();
      return writeOnboardingTask(context, id, state);
    },
    onSuccess: async (task) => {
      const key = [...scope, "tasks"];
      // A list read that left before this write could answer after it with
      // the older state: cancel it, merge into what the cache holds, and
      // read the whole list again, which now includes the write.
      const inFlight = queryClient.isFetching({ queryKey: key, exact: true }) > 0;
      await queryClient.cancelQueries({ queryKey: key, exact: true });
      const tasks = queryClient.getQueryData<OnboardingTask[]>(key);
      if (tasks) queryClient.setQueryData(key, mergeOnboardingTask(tasks, task));
      if (!tasks || inFlight) void queryClient.invalidateQueries({ queryKey: key, exact: true });
    },
  });
}

/**
 * Records a task when the server keeps tasks, deciding at write time rather
 * than when the caller rendered: the capabilities may still be loading when
 * the person acts (a picker opened directly), and the read is awaited then.
 * The write is best effort and never throws into the caller.
 */
export function useRecordOnboardingTask() {
  const queryClient = useQueryClient();
  const { context, scope } = useOnboardingContext();
  const { mutate } = useWriteOnboardingTask();
  return useCallback(
    async (id: string, state: OnboardingTaskState) => {
      if (!context) return;
      try {
        const capabilities = await queryClient.ensureQueryData({
          queryKey: [...scope, "capabilities"],
          queryFn: () => readOnboardingCapabilities(context),
        });
        if (capabilities.tasks === true) mutate({ id, state });
      } catch {
        // No capabilities, no task: the picker's own save stands.
      }
    },
    // eslint-disable-next-line react-hooks/exhaustive-deps -- scope is derived from context
    [queryClient, context, mutate],
  );
}
