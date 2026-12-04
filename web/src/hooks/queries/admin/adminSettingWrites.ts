import { onlineManager } from "@tanstack/react-query";

import * as api from "@/api/v2/adminAccountSettings";

import { SettingWriteOfflineError, settingWriteOptions } from "../settingWriteOffline";

/**
 * Options for an admin's writes to a user's settings. They share one mutation
 * scope, so they go out one at a time in the order they were made. A save made
 * while a reset is still answering is sent only after the reset has answered
 * and dropped its row from the cached list, so the reset can't drop the row
 * the save stores.
 */
export const adminSettingWriteOptions = {
  ...settingWriteOptions,
  scope: { id: "admin-setting-write" },
  retry: false,
} as const;

// `settingWriteOptions` checks for a connection when a write is queued. A
// write that waited behind another checks again when it is sent, so one made
// online is still refused unsent if the connection dropped while it waited.
function refuseOffline() {
  if (!onlineManager.isOnline()) throw new SettingWriteOfflineError();
}

export function setAdminSettingValue(...args: Parameters<typeof api.setAdminSettingValue>) {
  refuseOffline();
  return api.setAdminSettingValue(...args);
}

export function deleteAdminSettingValue(...args: Parameters<typeof api.deleteAdminSettingValue>) {
  refuseOffline();
  return api.deleteAdminSettingValue(...args);
}
