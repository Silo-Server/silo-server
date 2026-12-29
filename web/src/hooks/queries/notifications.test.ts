import { beforeEach, afterEach, expect, it, vi } from "vitest";
import { QueryClient } from "@tanstack/react-query";
import { cleanup } from "@testing-library/react";
import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import { notificationInboxKeys, applyNotificationRead, notificationToast } from "./notifications";
const row = {
  id: "delivery-1",
  type: "episode.available",
  profile_id: "owner",
  reason_flags: {},
  created_at: "2026-01-01T00:00:00.000Z",
  read_at: null,
};
beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("account");
  setProfileId("owner");
  setProfileToken(null);
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});
it("invalidates cutoff events without marking ambiguous millisecond deliveries read", () => {
  const client = new QueryClient();
  const key = notificationInboxKeys.list("all");
  client.setQueryData(key, {
    pages: [{ notifications: [row, { ...row, id: "delivery-2" }], read_cutoff: "frozen" }],
    pageParams: [undefined],
  });
  client.setQueryData(notificationInboxKeys.count(), 2);
  applyNotificationRead(client, {
    profile_id: "owner",
    through_created_at: "2026-01-01T00:00:00.000100Z",
    through_id: "delivery-1",
  });
  expect(client.getQueryState(key)?.isInvalidated).toBe(true);
  expect(client.getQueryData(notificationInboxKeys.count())).toBe(2);
  expect(client.getQueryData(key)).toMatchObject({
    pages: [{ notifications: [{ read_at: null }, { read_at: null }], read_cutoff: "frozen" }],
  });
});
it("preserves single-item and legacy all-read reducers and ignores another profile", () => {
  const client = new QueryClient();
  const key = notificationInboxKeys.list("all");
  client.setQueryData(key, {
    pages: [{ notifications: [row, { ...row, id: "delivery-2" }] }],
    pageParams: [undefined],
  });
  client.setQueryData(notificationInboxKeys.count(), 2);
  applyNotificationRead(client, { profile_id: "other", all: true });
  expect(client.getQueryData(notificationInboxKeys.count())).toBe(2);
  applyNotificationRead(client, { profile_id: "owner", id: row.id });
  expect(client.getQueryData(notificationInboxKeys.count())).toBe(1);
  applyNotificationRead(client, { profile_id: "owner", all: true });
  expect(client.getQueryData(notificationInboxKeys.count())).toBe(0);
  expect(client.getQueryData(key)).toMatchObject({
    pages: [
      {
        notifications: [
          { id: row.id, read_at: expect.any(String) },
          { id: "delivery-2", read_at: expect.any(String) },
        ],
      },
    ],
  });
});
it("leaves the server's default episode title out of the toast", () => {
  const episode = { ...row, series_title: "Paper Lanterns", season_number: 1, episode_number: 2 };
  expect(notificationToast({ ...episode, episode_title: "Episode 2" })?.description).toBe("S1E2");
  expect(notificationToast({ ...episode, episode_title: "Low Tide" })?.description).toBe(
    "S1E2 — Low Tide",
  );
});
