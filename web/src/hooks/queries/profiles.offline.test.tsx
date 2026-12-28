// A profile edit held until reconnect replaces whatever another browser
// changed the same field to in the meantime, so these writes go out at once
// and fail while offline, with the save-failed message rather than the
// browser's own network error text.
import { createElement, type ReactNode } from "react";
import { QueryClient, QueryClientProvider, onlineManager } from "@tanstack/react-query";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import listProfilesOk from "../../../../contracts/api/v2/fixtures/list_profiles_ok.json";
import { setAccessToken, setProfileId, setRefreshToken } from "@/api/client";
import type { Profile } from "@/api/types";
import { profileKeys } from "./keys";
import {
  profileFromV2,
  useDeleteProfileAvatar,
  useProfiles,
  useUpdateProfile,
  useUploadProfileAvatar,
} from "./profiles";
import { invalidateHouseholdProfiles } from "./requestPolicyRefresh";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

type Mutation = { isError: boolean };
type Row = {
  name: string;
  useHook: () => Mutation;
  send: (hook: Mutation) => void;
  failed: string;
};
function row<T extends Mutation>(useHook: () => T, send: (hook: T) => void, failed: string): Row {
  return { name: useHook.name, useHook, send: send as (hook: Mutation) => void, failed };
}

const profile = { id: "profile-a", avatar_source: "upload" } as Profile;

beforeEach(() => {
  setAccessToken("synthetic-access");
  setRefreshToken("synthetic-refresh");
  setProfileId("profile-a");
});
afterEach(() => {
  cleanup();
  onlineManager.setOnline(true);
  vi.unstubAllGlobals();
  vi.mocked(toast.error).mockClear();
});

it.each([
  row(
    useUpdateProfile,
    (h) => h.mutate({ id: "profile-a", body: { subtitle_mode: "always" } }),
    "Failed to save profile",
  ),
  row(
    useUploadProfileAvatar,
    (h) => h.mutate({ id: "profile-a", file: new File(["x"], "a.png", { type: "image/png" }) }),
    "Failed to upload avatar",
  ),
  row(useDeleteProfileAvatar, (h) => h.mutate(profile), "Failed to remove avatar"),
])(
  "$name sends an offline edit at once instead of holding it",
  async ({ useHook, send, failed }) => {
    onlineManager.setOnline(false);
    const fetchMock = vi.fn().mockRejectedValue(new TypeError("Failed to fetch"));
    vi.stubGlobal("fetch", fetchMock);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const wrapper = ({ children }: { children: ReactNode }) =>
      createElement(QueryClientProvider, { client }, children);
    const { result } = renderHook(useHook, { wrapper });
    act(() => send(result.current));
    await waitFor(() => expect(result.current.isError).toBe(true));
    expect(fetchMock).toHaveBeenCalled();
    expect(toast.error).toHaveBeenCalledWith(failed);
  },
);

it.each(["succeeds", "rejects"])(
  "finishes removing the avatar when the offline reread %s",
  async (outcome) => {
    const [original] = listProfilesOk.items;
    if (!original) throw new Error("Expected a profile in the household fixture");
    const uploaded = profileFromV2({ ...original, id: profile.id, avatar_source: "upload" });
    const refreshed = {
      ...original,
      id: uploaded.id,
      name: "Refreshed profile",
      avatar: "",
      avatar_url: "",
      avatar_source: "none",
    };
    let finishDelete!: (response: Response) => void;
    const pendingDelete = new Promise<Response>((resolve) => {
      finishDelete = resolve;
    });
    const fetchMock = vi.fn().mockReturnValueOnce(pendingDelete);
    if (outcome === "rejects") fetchMock.mockRejectedValueOnce(new TypeError("Failed to fetch"));
    else fetchMock.mockResolvedValueOnce(Response.json({ ...listProfilesOk, items: [refreshed] }));
    vi.stubGlobal("fetch", fetchMock);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    client.setQueryData(profileKeys.list(), { profiles: [uploaded] });
    const wrapper = ({ children }: { children: ReactNode }) =>
      createElement(QueryClientProvider, { client }, children);
    const { result } = renderHook(useDeleteProfileAvatar, { wrapper });
    act(() => result.current.mutate(uploaded));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));

    await act(async () => {
      onlineManager.setOnline(false);
      finishDelete(new Response(null, { status: 204 }));
    });
    await waitFor(() => expect(result.current.isSuccess).toBe(true));
    expect(fetchMock).toHaveBeenCalledTimes(2);
    const expected = {
      id: uploaded.id,
      name: outcome === "rejects" ? uploaded.name : refreshed.name,
      avatar: "",
      avatar_source: "none",
    };
    expect(result.current.data).toMatchObject(expected);
    expect(client.getQueryData(profileKeys.list())).toMatchObject({ profiles: [expected] });
    expect(onlineManager.isOnline()).toBe(false);
    expect(toast.error).not.toHaveBeenCalled();
  },
);

it.each([
  ["with an active household observer", true],
  ["without an active household observer", false],
])("keeps the avatar cleared when the offline reread is cancelled %s", async (_, observed) => {
  const [original] = listProfilesOk.items;
  if (!original) throw new Error("Expected a profile in the household fixture");
  const uploaded = profileFromV2({ ...original, id: profile.id, avatar_source: "upload" });
  const newer = { ...uploaded, name: "Edited profile", requests_allowed: false };
  let finishReread!: (response: Response) => void;
  const pendingReread = new Promise<Response>((resolve) => {
    finishReread = resolve;
  });
  const fetchMock = vi
    .fn()
    .mockResolvedValueOnce(new Response(null, { status: 204 }))
    .mockReturnValueOnce(pendingReread)
    .mockRejectedValue(new TypeError("Failed to fetch"));
  vi.stubGlobal("fetch", fetchMock);
  onlineManager.setOnline(false);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(profileKeys.list(), { profiles: [newer] });
  const wrapper = ({ children }: { children: ReactNode }) =>
    createElement(QueryClientProvider, { client }, children);
  if (observed) renderHook(useProfiles, { wrapper });
  const { result } = renderHook(useDeleteProfileAvatar, { wrapper });
  act(() => result.current.mutate(uploaded));
  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));

  await act(async () => {
    await invalidateHouseholdProfiles(client);
    finishReread(Response.json(listProfilesOk));
  });
  await waitFor(() => expect(result.current.isSuccess).toBe(true));
  const expected = { ...newer, avatar: "", avatar_url: undefined, avatar_source: "none" };
  expect(result.current.data).toEqual(expected);
  expect(client.getQueryData(profileKeys.list())).toMatchObject({ profiles: [expected] });
  expect(onlineManager.isOnline()).toBe(false);
});
