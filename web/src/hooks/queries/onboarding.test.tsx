import type { ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import type { OnboardingTask } from "@/api/v2/onboarding";
import {
  useOnboardingCapabilities,
  useOnboardingTasks,
  useRecordOnboardingTask,
  useWriteOnboardingTask,
} from "./onboarding";

const api = vi.hoisted(() => ({ write: vi.fn(), list: vi.fn(), capabilities: vi.fn() }));
const context = { serverOrigin: "o", authContextVersion: 1, profileId: "p1", profileToken: null };

vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => context,
}));
vi.mock("@/api/v2/onboarding", async (original) => ({
  ...(await original<typeof import("@/api/v2/onboarding")>()),
  writeOnboardingTask: api.write,
  listOnboardingTasks: api.list,
  readOnboardingCapabilities: api.capabilities,
}));

beforeEach(() => {
  api.write.mockReset();
  api.list.mockReset();
  api.capabilities.mockReset();
});

const task = (id: string, state: OnboardingTask["state"]): OnboardingTask => ({
  id,
  state,
  surface: "web",
  updated_at: "2026-12-19T00:00:00Z",
});

function setup() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
  const key = ["onboarding", "o", 1, "p1", null, "tasks"];
  return { client, wrapper, key };
}

it("doesn't stand one written task in for a list it never read", async () => {
  const { client, wrapper, key } = setup();
  api.write.mockResolvedValue(task("tip.x", "dismissed"));
  const { result } = renderHook(() => useWriteOnboardingTask(), { wrapper });
  await act(() => result.current.mutateAsync({ id: "tip.x", state: "dismissed" }));
  // A later read must fetch the whole list, including tips dismissed before.
  expect(client.getQueryData(key)).toBeUndefined();
});

it("never lets a late weaker answer downgrade the cached list", async () => {
  const { client, wrapper, key } = setup();
  api.list.mockResolvedValue([
    task("playback_preferences", "answered"),
    task("tip.y", "dismissed"),
  ]);
  const tasks = renderHook(() => useOnboardingTasks(), { wrapper });
  await vi.waitFor(() => expect(tasks.result.current.data).toHaveLength(2));

  api.write.mockResolvedValue(task("playback_preferences", "deferred"));
  const { result } = renderHook(() => useWriteOnboardingTask(), { wrapper });
  await act(() => result.current.mutateAsync({ id: "playback_preferences", state: "deferred" }));
  expect(client.getQueryData<OnboardingTask[]>(key)).toEqual([
    task("playback_preferences", "answered"),
    task("tip.y", "dismissed"),
  ]);
});

it("doesn't let a list read started before a write overwrite it", async () => {
  const { client, wrapper, key } = setup();
  api.list.mockResolvedValueOnce([task("playback_preferences", "deferred")]);
  const tasks = renderHook(() => useOnboardingTasks(), { wrapper });
  await vi.waitFor(() => expect(tasks.result.current.data).toHaveLength(1));

  // A refetch leaves with the old state and answers after the write.
  let answerStale: (value: OnboardingTask[]) => void = () => undefined;
  api.list.mockImplementationOnce(
    () => new Promise<OnboardingTask[]>((resolve) => (answerStale = resolve)),
  );
  void client.refetchQueries({ queryKey: key, exact: true });
  await vi.waitFor(() => expect(api.list).toHaveBeenCalledTimes(2));

  api.write.mockResolvedValue(task("playback_preferences", "answered"));
  api.list.mockResolvedValue([task("playback_preferences", "answered")]);
  const { result } = renderHook(() => useWriteOnboardingTask(), { wrapper });
  await act(() => result.current.mutateAsync({ id: "playback_preferences", state: "answered" }));
  await act(async () => answerStale([task("playback_preferences", "deferred")]));

  await vi.waitFor(() =>
    expect(client.getQueryData<OnboardingTask[]>(key)).toEqual([
      task("playback_preferences", "answered"),
    ]),
  );
  // Settle: the stale answer must not land later either.
  await new Promise((resolve) => setTimeout(resolve, 20));
  expect(client.getQueryData<OnboardingTask[]>(key)).toEqual([
    task("playback_preferences", "answered"),
  ]);
});

// A picker opened directly can be saved before the capabilities answer; the
// task is recorded once they do, and only when the server keeps tasks.
it("records a task once capabilities still loading resolve", async () => {
  const { wrapper } = setup();
  let answer: (value: object) => void = () => undefined;
  api.capabilities.mockImplementationOnce(() => new Promise((resolve) => (answer = resolve)));
  api.write.mockResolvedValue(task("favorites", "answered"));
  const { result } = renderHook(
    () => ({ capabilities: useOnboardingCapabilities(), record: useRecordOnboardingTask() }),
    { wrapper },
  );
  expect(result.current.capabilities.isPending).toBe(true);
  const recorded = result.current.record("favorites", "answered");
  await act(async () => answer({ tasks: true }));
  await recorded;
  await vi.waitFor(() =>
    expect(api.write).toHaveBeenCalledWith(expect.anything(), "favorites", "answered"),
  );
  expect(api.capabilities).toHaveBeenCalledTimes(1);
});

it("records nothing on a server without tasks", async () => {
  const { wrapper } = setup();
  api.capabilities.mockResolvedValue({ tasks: false });
  const { result } = renderHook(() => useRecordOnboardingTask(), { wrapper });
  await act(() => result.current("favorites", "answered"));
  expect(api.write).not.toHaveBeenCalled();
});
