import type { ComponentType } from "react";

export type AdminSettingsPageImport = () => Promise<{ default: ComponentType }>;

export const ADMIN_SETTINGS_IMPORTS: Record<string, AdminSettingsPageImport> = {
  general: () => import("./GeneralSettings"),
  appearance: () => import("./AppearanceSettings"),
  security: () => import("./SecurityAccessSettings"),
  "sign-in": () => import("./SignInSettings"),
  library: () => import("./LibraryMetadataSettings"),
  autoscan: () => import("./AutoscanSettings"),
  playback: () => import("./PlaybackSettings"),
  downloads: () => import("./DownloadsSettings"),
  requests: () => import("./RequestsSettings"),
  issues: () => import("./IssuesSettings"),
  providers: () => import("./ProvidersSettings"),
  ai: () => import("./AISettings"),
  notifications: () => import("./NotificationsAdminSettings"),
  compatibility: () => import("./CompatibilityProxiesSettings"),
  "network-access": () => import("./NetworkAccessSettings"),
  storage: () => import("./StorageSettings"),
  search: () => import("./SearchSettings"),
  logging: () => import("./LoggingSettings"),
  email: () => import("./EmailSettings"),
  "live-tv": () => import("./LiveTvSettings"),
};

/** Preloads one admin settings page chunk on nav intent. */
export function preloadAdminSettingsPage(id: string): Promise<unknown> {
  return ADMIN_SETTINGS_IMPORTS[id]?.().catch(() => undefined) ?? Promise.resolve();
}
