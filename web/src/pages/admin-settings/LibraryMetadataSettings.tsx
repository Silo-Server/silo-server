import { useQueryClient } from "@tanstack/react-query";
import { RotateCcw } from "lucide-react";

import { AdvancedSection } from "@/components/settings/AdvancedSection";
import { SettingsPageHeader } from "@/components/settings/SettingsPageHeader";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useAdminNodes } from "@/hooks/queries/admin/nodes";
import {
  useAdminRatingSourceCapabilities,
  useAdminRatingSources,
} from "@/hooks/queries/admin/ratingSources";
import { useRestartKeys } from "@/hooks/useRestartKeys";
import { useT, type Translate } from "@/i18n";
import { languageOptions } from "@/player/utils/languageNames";
import { useSettingsForm } from "@/hooks/useSettingsForm";
import { FieldGroup } from "./FieldGroup";
import {
  EXTRA_RATING_SOURCES_KEY,
  groupRatingSourcesByPlugin,
  parseRatingSources,
  saveAndRefreshRatings,
  toggleRatingSource,
  undeclaredRatingSources,
} from "./ratingSources";
import { SaveBar } from "@/components/SaveBar";
import { missingTitleGraceOptions } from "./missingTitleGrace";
import {
  SUBTITLE_SYNC_EXECUTION_DEFAULT,
  hasUsableTranscodeNode,
  isNodeBackedExecution,
  subtitleSyncExecutionOptions,
} from "./playbackSettings.utils";
import { SavedLanguagesField } from "./SavedLanguagesField";
import { SettingField, SettingFieldStatus } from "./SettingField";
import { WORKER_SETTING_DEFAULTS, hasWorkerOverrides } from "./settingsWorkerDefaults";

const SAVED_LANGUAGES_KEY = "metadata.saved_languages";

// Skip markers are on Playback, search on its own Search page, and saving
// provider artwork on Storage; none of their keys are loaded here.
const GENERAL_KEYS = [
  "catalog.scope_versions_to_library",
  "catalog.show_unavailable_episodes",
  "metadata.fallback_language",
  SAVED_LANGUAGES_KEY,
];

// The server takes two-letter codes; regional variants such as pt-BR are left out.
function fallbackLanguageOptions(t: Translate) {
  return [
    ...languageOptions()
      .filter((lang) => !lang.code.includes("-"))
      .map((lang) => ({
        value: lang.code,
        label: lang.label,
      })),
    {
      value: "original",
      label: t("web.admin.settings.libraryMetadata.general.fallbackLanguage.original"),
    },
  ];
}

// Not a browsing preference: a rule about what a profile with a maximum
// content rating may see at all.
const MATURITY_KEYS = ["access.unrated_content"];

const RATINGS_KEYS = [EXTRA_RATING_SOURCES_KEY];

// How many files, lookups, and images run at once is what decides scan speed
// on a given machine, so the three worker counts are shown; the person lookup
// rate and the matcher batch are tuning behind Advanced.
const SCANNER_ADVANCED_KEYS = ["metadata.person_refresh_per_minute", "matcher.batch_size"];

const SCANNER_KEYS = [
  "scanner.workers",
  "matcher.workers",
  "metadata.image_workers",
  ...SCANNER_ADVANCED_KEYS,
];

// Each library turns real-time monitoring on or off in its own settings, so the
// server-wide switch only appears while it is off: the library editor sends an
// admin here to turn it back on.
const REALTIME_MONITORING_KEY = "scanner.realtime_monitoring";

const MISSING_TITLE_GRACE_KEY = "scanner.file_removal_grace";

const SCANNING_GROUP_KEYS = [REALTIME_MONITORING_KEY, MISSING_TITLE_GRACE_KEY, ...SCANNER_KEYS];

// Subtitle sync aligns a subtitle file that is already there, so it sits with
// the other per-file analysis here rather than with the subtitle providers that
// supply the files. Where the audio is decoded is placement, behind Advanced.
const SUBTITLE_SYNC_ADVANCED_KEYS = ["subtitles.sync_execution", "subtitles.sync_node_capacity"];

const SUBTITLE_SYNC_KEYS = ["subtitles.auto_sync", ...SUBTITLE_SYNC_ADVANCED_KEYS];

const KEYS = [
  ...GENERAL_KEYS,
  ...SCANNING_GROUP_KEYS,
  ...MATURITY_KEYS,
  ...RATINGS_KEYS,
  ...SUBTITLE_SYNC_KEYS,
];

export default function LibraryMetadataSettings() {
  const t = useT();
  const form = useSettingsForm({ keys: KEYS });
  const restartKeys = useRestartKeys();
  // An older API node has no rating source list, so the Ratings group shows
  // only where the server says it has one.
  const { data: ratingSourceCapabilities } = useAdminRatingSourceCapabilities();
  const pluginRatingSources = ratingSourceCapabilities?.plugin_declared_sources === true;
  const ratingSources = useAdminRatingSources(pluginRatingSources);
  const queryClient = useQueryClient();

  // A saved rating choice also refreshes cached title pages and cards.
  const handleSave = () => saveAndRefreshRatings(form, queryClient);
  const anyDirty = (keys: string[]) => keys.some((key) => form.isDirty(key));
  const allRestart = (keys: string[]) => keys.every((key) => restartKeys.has(key));
  // Restoring stages every worker value at once; the save bar still confirms
  // it. The button is only offered while something differs from the default,
  // so an untouched group never shows a control that would do nothing.
  // A count the environment sets is not the admin's to restore.
  const restorable = (key: string) => !form.envVar(key);
  const workerOverrides = hasWorkerOverrides(form.getValue, restorable);
  const showRealtimeSwitch =
    form.getPersistedValue(REALTIME_MONITORING_KEY) === "false" ||
    form.isDirty(REALTIME_MONITORING_KEY);
  function restoreWorkerDefaults() {
    for (const [key, fallback] of Object.entries(WORKER_SETTING_DEFAULTS)) {
      if (restorable(key) && form.getValue(key) !== fallback) form.setValue(key, fallback);
    }
  }

  const extraRatingSources = parseRatingSources(form.getValue(EXTRA_RATING_SOURCES_KEY));
  const ratingSourceGroups = groupRatingSourcesByPlugin(ratingSources.data?.items ?? []);
  // Listed from the saved value too, so a switch turned off stays on the page
  // until the change is saved.
  const undeclaredSources = ratingSources.isSuccess
    ? undeclaredRatingSources(
        [
          ...parseRatingSources(form.getPersistedValue(EXTRA_RATING_SOURCES_KEY)),
          ...extraRatingSources,
        ],
        ratingSources.data.items,
      )
    : [];
  const setRatingSource = (source: string, on: boolean) =>
    form.setValue(
      EXTRA_RATING_SOURCES_KEY,
      toggleRatingSource(form.getValue(EXTRA_RATING_SOURCES_KEY), source, on),
    );

  // Gate the node-backed sync modes only on a node list we actually have:
  // while the query is in flight or after it failed, leave every option
  // reachable rather than blocking a valid choice on a transient error.
  const nodes = useAdminNodes();
  const transcodeNodeAvailable = !nodes.isSuccess || hasUsableTranscodeNode(nodes.data);
  const syncExecution =
    form.getValue("subtitles.sync_execution") || SUBTITLE_SYNC_EXECUTION_DEFAULT;
  const syncOnNodes = isNodeBackedExecution(syncExecution);
  // An unsaved capacity stays in view after placement moves off the nodes, so
  // the save bar never counts a change the admin cannot see.
  const showSyncCapacity = syncOnNodes || form.isDirty("subtitles.sync_node_capacity");

  if (form.isLoading) {
    return (
      <div
        className="space-y-6"
        role="status"
        aria-label={t("web.admin.settings.fields.loadingSettings")}
      >
        <Skeleton className="h-8 w-48" />
        <Skeleton className="h-32 w-full" />
        <Skeleton className="h-32 w-full" />
        <Skeleton className="h-40 w-full" />
        <span className="sr-only">{t("web.admin.settings.fields.loadingSettings")}</span>
      </div>
    );
  }

  return (
    <div className="flex h-full flex-col">
      <SettingsPageHeader title={t("web.admin.settings.libraryMetadata.title")} />

      <div className="flex-1 space-y-5">
        <FieldGroup
          label={t("web.admin.settings.libraryMetadata.general.group")}
          restartAll={allRestart(GENERAL_KEYS)}
          dirty={anyDirty(GENERAL_KEYS)}
        >
          {/* Shown as the opposite of the stored key: on is the default, where
              catalog.scope_versions_to_library is false. */}
          <SettingField
            label={t("web.admin.settings.libraryMetadata.general.allVersions.label")}
            type="toggle"
            description={t("web.admin.settings.libraryMetadata.general.allVersions.description")}
            value={form.getValue("catalog.scope_versions_to_library") === "true" ? "false" : "true"}
            onChange={(value) =>
              form.setValue(
                "catalog.scope_versions_to_library",
                value === "true" ? "false" : "true",
              )
            }
            restartRequired={restartKeys.has("catalog.scope_versions_to_library")}
          />
          <SettingField
            label={t("web.admin.settings.libraryMetadata.general.unavailableEpisodes.label")}
            type="toggle"
            description={t(
              "web.admin.settings.libraryMetadata.general.unavailableEpisodes.description",
            )}
            value={
              form.getValue("catalog.show_unavailable_episodes") === "false" ? "false" : "true"
            }
            onChange={(value) => form.setValue("catalog.show_unavailable_episodes", value)}
            restartRequired={restartKeys.has("catalog.show_unavailable_episodes")}
          />
          <SettingField
            label={t("web.admin.settings.libraryMetadata.general.fallbackLanguage.label")}
            type="select"
            description={t(
              "web.admin.settings.libraryMetadata.general.fallbackLanguage.description",
            )}
            value={form.getValue("metadata.fallback_language") || "en"}
            onChange={(value) => form.setValue("metadata.fallback_language", value)}
            options={fallbackLanguageOptions(t)}
            restartRequired={restartKeys.has("metadata.fallback_language")}
          />
          <SavedLanguagesField
            value={form.getValue(SAVED_LANGUAGES_KEY)}
            persistedValue={form.getPersistedValue(SAVED_LANGUAGES_KEY)}
            onChange={(value) => form.setValue(SAVED_LANGUAGES_KEY, value)}
          />
        </FieldGroup>

        <FieldGroup
          label={t("web.admin.settings.libraryMetadata.scanning.group")}
          restartAll={allRestart(SCANNING_GROUP_KEYS)}
          dirty={anyDirty(SCANNING_GROUP_KEYS)}
          actions={
            workerOverrides ? (
              <Button
                type="button"
                variant="ghost"
                size="xs"
                className="text-muted-foreground hover:text-foreground"
                onClick={restoreWorkerDefaults}
              >
                <RotateCcw aria-hidden="true" />
                {t("web.admin.settings.libraryMetadata.scanning.restoreDefaults")}
              </Button>
            ) : undefined
          }
        >
          {showRealtimeSwitch && (
            <SettingField
              label={t("web.admin.settings.libraryMetadata.scanning.realtime.label")}
              type="toggle"
              description={t("web.admin.settings.libraryMetadata.scanning.realtime.description")}
              value={form.getValue(REALTIME_MONITORING_KEY) || "true"}
              onChange={(value) => form.setValue(REALTIME_MONITORING_KEY, value)}
              restartRequired={restartKeys.has(REALTIME_MONITORING_KEY)}
              managedByEnv={form.envVar(REALTIME_MONITORING_KEY)}
            />
          )}
          <SettingField
            label={t("web.admin.settings.libraryMetadata.scanning.missingTitles.label")}
            type="select"
            description={t("web.admin.settings.libraryMetadata.scanning.missingTitles.description")}
            value={form.getValue(MISSING_TITLE_GRACE_KEY) || "7d"}
            onChange={(value) => form.setValue(MISSING_TITLE_GRACE_KEY, value)}
            options={missingTitleGraceOptions(form.getPersistedValue(MISSING_TITLE_GRACE_KEY))}
            restartRequired={restartKeys.has(MISSING_TITLE_GRACE_KEY)}
            managedByEnv={form.envVar(MISSING_TITLE_GRACE_KEY)}
          />
          <SettingField
            label={t("web.admin.settings.libraryMetadata.scanning.scannerWorkers.label")}
            type="number"
            description={t(
              "web.admin.settings.libraryMetadata.scanning.scannerWorkers.description",
            )}
            value={form.getValue("scanner.workers")}
            onChange={(value) => form.setValue("scanner.workers", value)}
            restartRequired={restartKeys.has("scanner.workers")}
            managedByEnv={form.envVar("scanner.workers")}
          />
          <SettingField
            label={t("web.admin.settings.libraryMetadata.scanning.matcherWorkers.label")}
            type="number"
            description={t(
              "web.admin.settings.libraryMetadata.scanning.matcherWorkers.description",
            )}
            value={form.getValue("matcher.workers")}
            onChange={(value) => form.setValue("matcher.workers", value)}
            restartRequired={restartKeys.has("matcher.workers")}
            managedByEnv={form.envVar("matcher.workers")}
          />
          <SettingField
            label={t("web.admin.settings.libraryMetadata.scanning.imageWorkers.label")}
            type="number"
            description={t("web.admin.settings.libraryMetadata.scanning.imageWorkers.description")}
            value={form.getValue("metadata.image_workers")}
            onChange={(value) => form.setValue("metadata.image_workers", value)}
            restartRequired={restartKeys.has("metadata.image_workers")}
          />
          <AdvancedSection
            id="library.scanning"
            count={SCANNER_ADVANCED_KEYS.length}
            forceOpen={anyDirty(SCANNER_ADVANCED_KEYS)}
          >
            <SettingField
              label={t("web.admin.settings.libraryMetadata.scanning.personRefresh.label")}
              type="number"
              description={t(
                "web.admin.settings.libraryMetadata.scanning.personRefresh.description",
              )}
              value={form.getValue("metadata.person_refresh_per_minute")}
              onChange={(value) => form.setValue("metadata.person_refresh_per_minute", value)}
              restartRequired={restartKeys.has("metadata.person_refresh_per_minute")}
            />
            <SettingField
              label={t("web.admin.settings.libraryMetadata.scanning.matcherBatch.label")}
              type="number"
              description={t(
                "web.admin.settings.libraryMetadata.scanning.matcherBatch.description",
              )}
              value={form.getValue("matcher.batch_size")}
              onChange={(value) => form.setValue("matcher.batch_size", value)}
              restartRequired={restartKeys.has("matcher.batch_size")}
            />
          </AdvancedSection>
        </FieldGroup>

        <FieldGroup
          label={t("web.admin.settings.libraryMetadata.maturity.group")}
          description={t("web.admin.settings.libraryMetadata.maturity.description")}
          restartAll={allRestart(MATURITY_KEYS)}
        >
          <SettingField
            label={t("web.admin.settings.libraryMetadata.maturity.unrated.label")}
            type="select"
            description={t("web.admin.settings.libraryMetadata.maturity.unrated.description")}
            value={form.getValue("access.unrated_content") || "hide"}
            onChange={(value) => form.setValue("access.unrated_content", value)}
            options={[
              {
                value: "hide",
                label: t("web.admin.settings.libraryMetadata.maturity.unrated.hide"),
              },
              {
                value: "allow",
                label: t("web.admin.settings.libraryMetadata.maturity.unrated.allow"),
              },
            ]}
            restartRequired={restartKeys.has("access.unrated_content")}
          />
        </FieldGroup>

        {pluginRatingSources && (
          <FieldGroup
            label={t("web.admin.settings.libraryMetadata.ratings.group")}
            description={t("web.admin.settings.libraryMetadata.ratings.description")}
            restartAll={allRestart(RATINGS_KEYS)}
          >
            {ratingSources.isError && (
              <SettingFieldStatus tone="warn">
                {t("web.admin.settings.libraryMetadata.ratings.loadError")}
              </SettingFieldStatus>
            )}
            {ratingSources.isSuccess &&
              ratingSourceGroups.length === 0 &&
              undeclaredSources.length === 0 && (
                <SettingFieldStatus tone="muted">
                  {t("web.admin.settings.libraryMetadata.ratings.empty")}
                </SettingFieldStatus>
              )}
            {ratingSourceGroups.map(({ provider, sources }) => (
              <div
                key={provider}
                role="group"
                aria-label={t("web.admin.settings.libraryMetadata.ratings.fromProvider", {
                  provider,
                })}
              >
                <p className="text-muted-foreground pt-2 text-xs font-semibold">
                  {t("web.admin.settings.libraryMetadata.ratings.fromProvider", { provider })}
                </p>
                {sources.map(({ source, label }) => (
                  <SettingField
                    key={source}
                    label={label}
                    type="toggle"
                    value={String(extraRatingSources.includes(source))}
                    onChange={(value) => setRatingSource(source, value === "true")}
                    restartRequired={restartKeys.has(EXTRA_RATING_SOURCES_KEY)}
                  />
                ))}
              </div>
            ))}
            {undeclaredSources.length > 0 && (
              <div
                role="group"
                aria-label={t("web.admin.settings.libraryMetadata.ratings.undeclared.heading")}
              >
                <p className="text-muted-foreground pt-2 text-xs font-semibold">
                  {t("web.admin.settings.libraryMetadata.ratings.undeclared.heading")}
                </p>
                <p className="text-muted-foreground text-xs">
                  {t("web.admin.settings.libraryMetadata.ratings.undeclared.description")}
                </p>
                {undeclaredSources.map((source) => (
                  <SettingField
                    key={source}
                    label={source}
                    type="toggle"
                    value={String(extraRatingSources.includes(source))}
                    onChange={(value) => setRatingSource(source, value === "true")}
                    restartRequired={restartKeys.has(EXTRA_RATING_SOURCES_KEY)}
                  />
                ))}
              </div>
            )}
          </FieldGroup>
        )}

        <FieldGroup
          label={t("web.admin.settings.libraryMetadata.subtitleSync.group")}
          description={t("web.admin.settings.libraryMetadata.subtitleSync.description")}
          restartAll={allRestart(SUBTITLE_SYNC_KEYS)}
          dirty={anyDirty(SUBTITLE_SYNC_KEYS)}
        >
          <SettingField
            label={t("web.admin.settings.libraryMetadata.subtitleSync.auto.label")}
            type="toggle"
            description={t("web.admin.settings.libraryMetadata.subtitleSync.auto.description")}
            dirty={form.isDirty("subtitles.auto_sync")}
            value={form.getValue("subtitles.auto_sync") || "true"}
            onChange={(value) => form.setValue("subtitles.auto_sync", value)}
            restartRequired={restartKeys.has("subtitles.auto_sync")}
          />
          <AdvancedSection
            id="library.subtitle_sync"
            count={showSyncCapacity ? 2 : 1}
            forceOpen={
              anyDirty(SUBTITLE_SYNC_ADVANCED_KEYS) ||
              // A node-only mode with no node to run on is stranded work;
              // its warning must not sit inside a closed disclosure.
              (!transcodeNodeAvailable && syncExecution === "transcode_nodes_only")
            }
          >
            <SettingField
              label={t("web.admin.settings.libraryMetadata.subtitleSync.execution.label")}
              type="select"
              description={t(
                "web.admin.settings.libraryMetadata.subtitleSync.execution.description",
              )}
              options={subtitleSyncExecutionOptions(syncExecution, transcodeNodeAvailable)}
              status={
                !transcodeNodeAvailable && syncOnNodes ? (
                  <SettingFieldStatus tone="warn">
                    {t("web.admin.settings.libraryMetadata.subtitleSync.execution.noNodes")}
                  </SettingFieldStatus>
                ) : undefined
              }
              dirty={form.isDirty("subtitles.sync_execution")}
              value={syncExecution}
              onChange={(value) => form.setValue("subtitles.sync_execution", value)}
              restartRequired={restartKeys.has("subtitles.sync_execution")}
            />
            {showSyncCapacity && (
              <SettingField
                label={t("web.admin.settings.libraryMetadata.subtitleSync.capacity.label")}
                type="number"
                description={t(
                  "web.admin.settings.libraryMetadata.subtitleSync.capacity.description",
                )}
                dirty={form.isDirty("subtitles.sync_node_capacity")}
                value={form.getValue("subtitles.sync_node_capacity")}
                onChange={(value) => form.setValue("subtitles.sync_node_capacity", value)}
                restartRequired={restartKeys.has("subtitles.sync_node_capacity")}
              />
            )}
          </AdvancedSection>
        </FieldGroup>
      </div>

      <SaveBar
        dirtyCount={form.dirtyCount}
        onSave={handleSave}
        onDiscard={form.discard}
        isSaving={form.isSaving}
      />
    </div>
  );
}
