import { useId, useState } from "react";
import { Link } from "react-router";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";

import { isCapturedProfileAuthorityActive } from "@/api/client";
import {
  adminTvScope,
  getAdminTvSettings,
  isTvEditConflict,
  patchAdminTvSettings,
  type AdminTvSettings,
  type AdminTvSettingsPatch,
  type Guarded,
} from "@/api/v2/adminTv";
import { readableErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { SaveBar } from "@/components/SaveBar";
import { SettingsPageHeader } from "@/components/settings/SettingsPageHeader";
import { Skeleton } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";
import { useRefreshLiveAccess } from "@/hooks/queries/admin/liveAccess";
import { adminTvKeys, useAdminTvSettings } from "@/hooks/queries/admin/tv";
import { tvKeys } from "@/hooks/queries/tvKeys";
import { useReportUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { numberText, useT } from "@/i18n";
import { TOUCH_HIT_AREA, TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";
import { SOURCES_HREF } from "@/pages/admin-tv/live/liveText";
import { useSingleFlight } from "@/pages/admin-tv/useGuardedEditor";

import { FieldGroup } from "./FieldGroup";
import { LiveBufferDefault } from "./LiveBufferDefault";
import { LiveTieBreak } from "./LiveTieBreak";
import { SETTINGS_NUMBER_WIDTH, SettingFieldRow } from "./SettingField";

const DEFAULT_REWIND_MINUTES = 30;
const MAX_REWIND_MINUTES = 60;
type Edits = Pick<
  AdminTvSettingsPatch,
  "enabled" | "live_enabled" | "show_source_groups" | "live_tie_break"
> & {
  // null disables rewind. Keep an empty or invalid field distinct from off.
  rewindMinutes?: string | null;
};
type Draft = { base: Guarded<AdminTvSettings>; edits: Edits };

function validMinutes(text: string) {
  const n = Number(text);
  return Number.isInteger(n) && n >= 1 && n <= MAX_REWIND_MINUTES;
}

function draftOn(base: Guarded<AdminTvSettings>, changes: Edits): Draft | null {
  const edits = { ...changes };
  if (edits.rewindMinutes === undefined) delete edits.rewindMinutes;
  if (edits.enabled === base.value.enabled) delete edits.enabled;
  if (edits.live_enabled === base.value.live_enabled) delete edits.live_enabled;
  if (edits.show_source_groups === (base.value.show_source_groups ?? true))
    delete edits.show_source_groups;
  if (edits.live_tie_break === (base.value.live_tie_break ?? "fewest_viewers"))
    delete edits.live_tie_break;
  const minutes = edits.rewindMinutes;
  if (
    minutes !== undefined &&
    (minutes === null
      ? base.value.timeshift_window_seconds === 0
      : validMinutes(minutes) && Number(minutes) * 60 === base.value.timeshift_window_seconds)
  ) {
    delete edits.rewindMinutes;
  }
  return Object.keys(edits).length === 0 ? null : { base, edits };
}

function settingsPatch({ rewindMinutes, ...patch }: Edits): AdminTvSettingsPatch {
  if (rewindMinutes === undefined) return patch;
  return {
    ...patch,
    timeshift_window_seconds: rewindMinutes === null ? 0 : Number(rewindMinutes) * 60,
  };
}

export default function LiveTvSettings() {
  const t = useT();
  const refreshLiveAccess = useRefreshLiveAccess();
  const label = t("web.tv.title");
  const settings = useAdminTvSettings();
  const queryClient = useQueryClient();
  const switchId = useId();
  const descriptionId = useId();
  const liveId = useId();
  const groupsId = useId();
  const timeshiftId = useId();
  const minutesId = useId();
  // The settings the admin staged, and the record they were staged against:
  // a background refresh must not move the validator under an edit.
  const [draft, setDraft] = useState<Draft | null>(null);
  const { pending: saving, run } = useSingleFlight();
  const [reloaded, setReloaded] = useState(false);
  const [reloadError, setReloadError] = useState("");
  const [error, setError] = useState("");

  const active =
    draft && isCapturedProfileAuthorityActive(draft.base.profileContext) ? draft : null;
  const base = active?.base ?? settings.data;
  const edits = active?.edits ?? {};
  const enabledDirty = edits.enabled !== undefined;
  const liveDirty = edits.live_enabled !== undefined;
  const groupsDirty = edits.show_source_groups !== undefined;
  const dirtyCount = Object.keys(edits).length;
  const savedSeconds = base?.value.timeshift_window_seconds ?? 0;
  const rewindDirty = edits.rewindMinutes !== undefined;
  const timeshifting = rewindDirty ? edits.rewindMinutes !== null : savedSeconds > 0;
  const invalidMinutes = edits.rewindMinutes != null && !validMinutes(edits.rewindMinutes);
  const canSave = !reloadError && !invalidMinutes;
  useReportUnsavedChanges(dirtyCount > 0, saving);

  function stage(next: Edits) {
    if (!base) return;
    const changed = draftOn(base, { ...edits, ...next });
    if (!changed) return discard();
    setError("");
    setDraft(changed);
  }

  function discard() {
    setDraft(null);
    setReloaded(false);
    setReloadError("");
    setError("");
  }

  function adopt(previous: AdminTvSettings, next: Guarded<AdminTvSettings>) {
    const scope = adminTvScope(next.profileContext);
    const queryKey = adminTvKeys.settings(scope);
    // A background read started before the save cannot replace the new validator.
    void queryClient.cancelQueries({ queryKey });
    queryClient.setQueryData(queryKey, next);
    const offerChanged =
      previous.enabled !== next.value.enabled || previous.live_enabled !== next.value.live_enabled;
    if (offerChanged) void refreshLiveAccess();
    if (previous.show_source_groups !== next.value.show_source_groups)
      void queryClient.invalidateQueries({
        queryKey: tvKeys.lineup(next.profileContext.profileId),
      });
    if (offerChanged || previous.timeshift_window_seconds !== next.value.timeshift_window_seconds) {
      void queryClient.invalidateQueries({
        queryKey: tvKeys.capabilities(next.profileContext.profileId),
      });
    }
  }

  function save() {
    if (!active || !canSave) return;
    return run(async () => {
      setError("");
      setReloaded(false);
      try {
        const saved = await patchAdminTvSettings(active.base, settingsPatch(active.edits));
        adopt(active.base.value, saved);
        discard();
        if (enabledDirty)
          toast.success(
            saved.value.enabled
              ? t("web.admin.tv.settings.turnedOn", { label })
              : t("web.admin.tv.settings.turnedOff", { label }),
          );
        if (!enabledDirty) toast.success(t("web.admin.tv.settings.saved", { label }));
      } catch (err) {
        if (isTvEditConflict(err)) await reconcile(active);
        else setError(readableErrorText(err, t("web.admin.tv.settings.saveFailed")));
      }
    });
  }

  /** The sparse edits survive a conflict. Untouched fields follow the new record. */
  async function reconcile(mine: Draft) {
    setReloadError("");
    try {
      const latest = await getAdminTvSettings(mine.base.profileContext);
      adopt(mine.base.value, latest);
      const next = draftOn(latest, mine.edits);
      setDraft(next);
      setReloaded(next !== null);
    } catch (err) {
      setReloadError(readableErrorText(err, t("web.admin.tv.access.settings.reloadFailed")));
    }
  }

  if (settings.isLoading)
    return (
      <div
        className="space-y-6"
        role="status"
        aria-label={t("web.admin.settings.fields.loadingSettings")}
      >
        <Skeleton className="h-8 w-48" />
        <Skeleton className="h-16 w-full" />
        <span className="sr-only">{t("web.admin.settings.fields.loadingSettings")}</span>
      </div>
    );

  return (
    <div className={cn("flex h-full flex-col", TOUCH_TARGETS)}>
      <SettingsPageHeader title={label} />
      <div className="flex-1 space-y-5">
        {!base ? (
          <div role="alert" className="space-y-2 text-sm">
            <p>{t("web.admin.tv.settings.loadFailed")}</p>
            <Button
              type="button"
              size="sm"
              variant="outline"
              onClick={() => void settings.refetch()}
            >
              {t("common.tryAgain")}
            </Button>
          </div>
        ) : (
          <FieldGroup
            label={t("web.admin.tv.streamLimits.general")}
            dirty={enabledDirty || liveDirty || groupsDirty}
          >
            <SettingFieldRow
              label={t("web.admin.tv.settings.enable", { label })}
              htmlFor={switchId}
              dirty={enabledDirty}
              description={t("web.admin.tv.liveAccess.settings.enable", { label })}
              descriptionId={descriptionId}
              status={
                <span className="text-muted-foreground text-[0.8125rem]">
                  {t("web.admin.tv.settings.manage", {
                    channels: (chunks) => (
                      <Link
                        className={cn("text-foreground underline", TOUCH_HIT_AREA)}
                        to="/admin/live/channels"
                      >
                        {chunks}
                      </Link>
                    ),
                    collections: (chunks) => (
                      <Link
                        className={cn("text-foreground underline", TOUCH_HIT_AREA)}
                        to="/admin/live/collections"
                      >
                        {chunks}
                      </Link>
                    ),
                  })}
                  <span className="mt-1 block">
                    {t("web.admin.tv.liveAccess.settings.where", {
                      groups: (chunks) => (
                        <Link
                          className={cn("text-foreground underline", TOUCH_HIT_AREA)}
                          to="/admin/access-groups"
                        >
                          {chunks}
                        </Link>
                      ),
                      users: (chunks) => (
                        <Link
                          className={cn("text-foreground underline", TOUCH_HIT_AREA)}
                          to="/admin/users"
                        >
                          {chunks}
                        </Link>
                      ),
                    })}
                  </span>
                </span>
              }
            >
              <Switch
                id={switchId}
                checked={edits.enabled ?? base.value.enabled}
                aria-describedby={descriptionId}
                disabled={saving}
                onCheckedChange={(next) => stage({ enabled: next })}
              />
            </SettingFieldRow>
            <SettingFieldRow
              label={t("web.admin.tv.settings.live")}
              htmlFor={liveId}
              dirty={liveDirty}
              description={t("web.admin.tv.settings.liveDescription")}
              descriptionId={liveId + "-description"}
              status={
                <span className="text-muted-foreground text-[0.8125rem]">
                  {t("web.admin.tv.settings.sources", {
                    sources: (chunks) => (
                      <Link
                        className={cn("text-foreground underline", TOUCH_HIT_AREA)}
                        to={SOURCES_HREF}
                      >
                        {chunks}
                      </Link>
                    ),
                  })}
                </span>
              }
            >
              <Switch
                id={liveId}
                checked={edits.live_enabled ?? base.value.live_enabled}
                aria-describedby={liveId + "-description"}
                disabled={saving}
                onCheckedChange={(next) => stage({ live_enabled: next })}
              />
            </SettingFieldRow>
            <SettingFieldRow
              label={t("web.admin.tv.settings.showGroups")}
              htmlFor={groupsId}
              dirty={groupsDirty}
              description={t("web.admin.tv.settings.showGroupsDescription")}
              descriptionId={groupsId + "-description"}
            >
              <Switch
                id={groupsId}
                checked={edits.show_source_groups ?? base.value.show_source_groups ?? true}
                aria-describedby={groupsId + "-description"}
                disabled={saving}
                onCheckedChange={(next) => stage({ show_source_groups: next })}
              />
            </SettingFieldRow>
          </FieldGroup>
        )}
        {base ? (
          <FieldGroup label={t("web.admin.settings.playback.title")} dirty={rewindDirty}>
            <SettingFieldRow
              label={t("web.admin.tv.streamLimits.timeshift")}
              htmlFor={timeshiftId}
              dirty={timeshifting !== savedSeconds > 0}
              description={t("web.admin.tv.streamLimits.timeshiftHelp")}
              descriptionId={timeshiftId + "-description"}
            >
              <Switch
                id={timeshiftId}
                checked={timeshifting}
                disabled={saving}
                aria-describedby={timeshiftId + "-description"}
                onCheckedChange={(on) =>
                  stage({
                    rewindMinutes: on
                      ? savedSeconds > 0
                        ? undefined
                        : String(DEFAULT_REWIND_MINUTES)
                      : null,
                  })
                }
              />
            </SettingFieldRow>
            {timeshifting && (
              <SettingFieldRow
                label={t("web.admin.tv.streamLimits.window")}
                htmlFor={minutesId}
                dirty={rewindDirty}
                description={t("web.admin.tv.streamLimits.windowHelp")}
                descriptionId={minutesId + "-description"}
                status={
                  invalidMinutes ? (
                    <p id={minutesId + "-error"} role="alert" className="text-destructive text-xs">
                      {t("web.admin.tv.settings.wholeRange", {
                        min: numberText(1),
                        max: numberText(MAX_REWIND_MINUTES),
                      })}
                    </p>
                  ) : null
                }
              >
                <Input
                  id={minutesId}
                  type="number"
                  min={1}
                  max={MAX_REWIND_MINUTES}
                  step={1}
                  className={cn("border-muted-foreground/25", SETTINGS_NUMBER_WIDTH)}
                  value={edits.rewindMinutes ?? String(Math.ceil(savedSeconds / 60))}
                  disabled={saving}
                  aria-invalid={invalidMinutes}
                  aria-describedby={minutesId + (invalidMinutes ? "-error" : "-description")}
                  onChange={(event) => stage({ rewindMinutes: event.target.value })}
                />
              </SettingFieldRow>
            )}
            <LiveBufferDefault />
          </FieldGroup>
        ) : null}
        {base ? (
          <LiveTieBreak
            value={edits.live_tie_break ?? base.value.live_tie_break ?? "fewest_viewers"}
            dirty={edits.live_tie_break !== undefined}
            disabled={saving}
            onChange={(live_tie_break) => stage({ live_tie_break })}
          />
        ) : null}
        {reloaded ? (
          <p role="status" className="text-sm">
            {t("web.admin.tv.access.settings.reloaded")}
          </p>
        ) : null}
        {reloadError && active ? (
          <div role="alert" className="space-y-2 text-sm">
            <p className="text-destructive">{reloadError}</p>
            <Button
              type="button"
              size="sm"
              variant="outline"
              disabled={saving}
              onClick={() => void run(() => reconcile(active))}
            >
              {t("common.tryAgain")}
            </Button>
          </div>
        ) : null}
        {error ? (
          <p role="alert" className="text-destructive text-sm">
            {error}
          </p>
        ) : null}
      </div>
      <SaveBar
        dirtyCount={dirtyCount}
        onSave={() => void save()}
        onDiscard={discard}
        isSaving={saving}
        canSave={canSave}
      />
    </div>
  );
}
