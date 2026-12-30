import { useId, useRef, useState } from "react";
import { Link } from "react-router";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";

import { isCapturedProfileAuthorityActive } from "@/api/client";
import {
  adminTvScope,
  getAdminTvSettings,
  isTvEditConflict,
  TV_SOURCE_LIMITS_MOST,
  type AdminTvSettings,
  type Guarded,
} from "@/api/v2/adminTv";
import { listAdminUsers } from "@/api/v2/adminUsers";
import { patchAdminTvSettings, type AdminTvSettingsPatch } from "@/api/v2/adminTvAccess";
import { readableErrorText } from "@/api/v2/request";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { SaveBar } from "@/components/SaveBar";
import { SettingsPageHeader } from "@/components/settings/SettingsPageHeader";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";
import { adminTvKeys, useAdminTvSettings } from "@/hooks/queries/admin/tv";
import { adminTvAccessKeys } from "@/hooks/queries/admin/tvAccess";
import { tvKeys } from "@/hooks/queries/tvKeys";
import { useReportUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { numberText, useT, type Translate } from "@/i18n";
import { TOUCH_HIT_AREA, TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";
import { counted, SOURCES_HREF } from "@/pages/admin-tv/live/liveText";
import { useSingleFlight } from "@/pages/admin-tv/useGuardedEditor";

import { FieldGroup } from "./FieldGroup";
import { LiveBufferDefault } from "./LiveBufferDefault";
import { LiveTieBreak } from "./LiveTieBreak";
import { SETTINGS_CONTROL_WIDTH, SETTINGS_NUMBER_WIDTH, SettingFieldRow } from "./SettingField";

const DEFAULT_REWIND_MINUTES = 30;
const MAX_REWIND_MINUTES = 60;
/** The limits on sources, each with the most the server takes for it. */
const SOURCE_LIMITS = [
  {
    field: "max_live_sources",
    max: TV_SOURCE_LIMITS_MOST.live,
    label: "web.admin.tv.settings.maxSources",
    description: "web.admin.tv.settings.maxSourcesDescription",
  },
  {
    field: "max_guide_sources",
    max: TV_SOURCE_LIMITS_MOST.guide,
    label: "web.admin.tv.settings.maxGuides",
    description: "web.admin.tv.settings.maxGuidesDescription",
  },
] as const;
type Edits = Pick<
  AdminTvSettingsPatch,
  "enabled" | "live_enabled" | "access_mode" | "show_source_groups" | "live_tie_break"
> & {
  // null disables rewind. Keep an empty or invalid field distinct from off.
  rewindMinutes?: string | null;
  max_live_sources?: string;
  max_guide_sources?: string;
};
type Draft = { base: Guarded<AdminTvSettings>; edits: Edits };

function wholeUpTo(text: string, max: number) {
  const n = Number(text);
  return Number.isInteger(n) && n >= 1 && n <= max;
}

function validMinutes(text: string) {
  return wholeUpTo(text, MAX_REWIND_MINUTES);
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
  if (edits.access_mode === (base.value.access_mode ?? "everyone")) delete edits.access_mode;
  const minutes = edits.rewindMinutes;
  if (
    minutes !== undefined &&
    (minutes === null
      ? base.value.timeshift_window_seconds === 0
      : validMinutes(minutes) && Number(minutes) * 60 === base.value.timeshift_window_seconds)
  ) {
    delete edits.rewindMinutes;
  }
  for (const { field, max } of SOURCE_LIMITS) {
    const text = edits[field];
    // Absent from an older server.
    const saved: number | undefined = base.value[field];
    if (
      text === undefined ||
      saved === undefined ||
      (wholeUpTo(text, max) && Number(text) === saved)
    )
      delete edits[field];
  }
  return Object.keys(edits).length === 0 ? null : { base, edits };
}

function settingsPatch({
  rewindMinutes,
  max_live_sources,
  max_guide_sources,
  ...edits
}: Edits): AdminTvSettingsPatch {
  const patch: AdminTvSettingsPatch = edits;
  if (rewindMinutes !== undefined)
    patch.timeshift_window_seconds = rewindMinutes === null ? 0 : Number(rewindMinutes) * 60;
  if (max_live_sources !== undefined) patch.max_live_sources = Number(max_live_sources);
  if (max_guide_sources !== undefined) patch.max_guide_sources = Number(max_guide_sources);
  return patch;
}

export default function LiveTvSettings() {
  const t = useT();
  const label = t("web.tv.title");
  const settings = useAdminTvSettings();
  const queryClient = useQueryClient();
  const switchId = useId();
  const descriptionId = useId();
  const liveId = useId();
  const groupsId = useId();
  const timeshiftId = useId();
  const minutesId = useId();
  const limitsId = useId();
  const modeId = useId();
  const modeDescriptionId = useId();
  // The settings the admin staged, and the record they were staged against:
  // a background refresh must not move the validator under an edit.
  const [draft, setDraft] = useState<Draft | null>(null);
  const [confirming, setConfirming] = useState(false);
  // Read the allowance counts when the dialog opens. They change independently of the settings.
  const [counts, setCounts] = useState<
    { state: "loading" } | { state: "failed" } | { state: "ready"; value: RestrictedCounts }
  >({ state: "loading" });
  const { pending: saving, run } = useSingleFlight();
  const countRead = useRef(0);
  const [reloaded, setReloaded] = useState(false);
  const [reloadError, setReloadError] = useState("");
  const [error, setError] = useState("");

  const active =
    draft && isCapturedProfileAuthorityActive(draft.base.profileContext) ? draft : null;
  const base = active?.base ?? settings.data;
  const edits = active?.edits ?? {};
  const mode = edits.access_mode ?? base?.value.access_mode ?? "everyone";
  const enabledDirty = edits.enabled !== undefined;
  const liveDirty = edits.live_enabled !== undefined;
  const groupsDirty = edits.show_source_groups !== undefined;
  const modeDirty = edits.access_mode !== undefined;
  const dirtyCount = Object.keys(edits).length;
  const savedSeconds = base?.value.timeshift_window_seconds ?? 0;
  const rewindDirty = edits.rewindMinutes !== undefined;
  const timeshifting = rewindDirty ? edits.rewindMinutes !== null : savedSeconds > 0;
  const invalidMinutes = edits.rewindMinutes != null && !validMinutes(edits.rewindMinutes);
  const invalidLimit = SOURCE_LIMITS.some(({ field, max }) => {
    const text = edits[field];
    return text !== undefined && !wholeUpTo(text, max);
  });
  const canSave = !reloadError && !invalidMinutes && !invalidLimit;
  useReportUnsavedChanges(dirtyCount > 0, saving);

  function stage(next: Edits) {
    if (!base) return;
    const changed = draftOn(base, { ...edits, ...next });
    if (!changed) return discard();
    setError("");
    setDraft(changed);
  }

  function discard() {
    setConfirming(false);
    setDraft(null);
    setReloaded(false);
    setReloadError("");
    setError("");
  }

  /** Only the latest count read may fill the confirmation: an older one finishing last is dropped. */
  async function readCounts(context: Guarded<AdminTvSettings>["profileContext"]) {
    const request = ++countRead.current;
    setCounts({ state: "loading" });
    try {
      const [fresh, users] = await Promise.all([
        getAdminTvSettings(context),
        listAdminUsers(context),
      ]);
      const access = fresh.value.restricted_access;
      const total = users.filter((user) => user.enabled).length;
      if (request === countRead.current)
        setCounts(access ? { state: "ready", value: { ...access, total } } : { state: "failed" });
    } catch {
      if (request === countRead.current) setCounts({ state: "failed" });
    }
  }

  /** A switch to restricted mode needs fresh counts before confirmation. */
  function requestSave() {
    if (!active || !canSave) return;
    if (edits.access_mode === "restricted") {
      setConfirming(true);
      void readCounts(active.base.profileContext);
    } else void save();
  }

  function adopt(previous: AdminTvSettings, next: Guarded<AdminTvSettings>) {
    const scope = adminTvScope(next.profileContext);
    const queryKey = adminTvKeys.settings(scope);
    // A background read started before the save cannot replace the new validator.
    void queryClient.cancelQueries({ queryKey });
    queryClient.setQueryData(queryKey, next);
    const modeChanged = previous.access_mode !== next.value.access_mode;
    if (modeChanged) void queryClient.invalidateQueries({ queryKey: adminTvAccessKeys.all(scope) });
    const accessChanged =
      modeChanged ||
      previous.enabled !== next.value.enabled ||
      previous.live_enabled !== next.value.live_enabled;
    if (accessChanged)
      void queryClient.resetQueries({ queryKey: adminTvAccessKeys.explanations(scope) });
    if (previous.show_source_groups !== next.value.show_source_groups)
      void queryClient.invalidateQueries({
        queryKey: tvKeys.lineup(next.profileContext.profileId),
      });
    if (
      accessChanged ||
      previous.timeshift_window_seconds !== next.value.timeshift_window_seconds
    ) {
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
        if (modeDirty)
          toast.success(
            saved.value.access_mode === "restricted"
              ? t("web.admin.tv.access.settings.restricted", { label })
              : t("web.admin.tv.access.settings.everyone", { label }),
          );
        if (!enabledDirty && !modeDirty) toast.success(t("web.admin.tv.settings.saved", { label }));
      } catch (err) {
        setConfirming(false);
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
              description={t("web.admin.tv.settings.enableDescription", { label })}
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
          <FieldGroup label={t("web.admin.tv.access.settings.group")} dirty={modeDirty}>
            <SettingFieldRow
              label={t("web.admin.tv.access.settings.mode", { label })}
              htmlFor={modeId}
              dirty={modeDirty}
              description={t("web.admin.tv.access.settings.modeDescription")}
              descriptionId={modeDescriptionId}
              status={
                <span className="flex flex-wrap gap-x-4 gap-y-1 text-[0.8125rem]">
                  <Link className={cn("underline", TOUCH_HIT_AREA)} to="/admin/users">
                    {t("web.admin.shell.nav.page.users.label")}
                  </Link>
                  <Link className={cn("underline", TOUCH_HIT_AREA)} to="/admin/access-groups">
                    {t("web.admin.shell.nav.page.accessGroups.label")}
                  </Link>
                </span>
              }
            >
              <Select
                value={mode}
                disabled={saving}
                onValueChange={(next) =>
                  stage({ access_mode: next === "restricted" ? "restricted" : "everyone" })
                }
              >
                <SelectTrigger
                  id={modeId}
                  className={SETTINGS_CONTROL_WIDTH}
                  aria-describedby={modeDescriptionId}
                >
                  <SelectValue />
                </SelectTrigger>
                <SelectContent className={TOUCH_TARGETS}>
                  <SelectItem value="everyone">
                    {t("web.admin.tv.access.settings.everyoneOption")}
                  </SelectItem>
                  <SelectItem value="restricted">
                    {t("web.admin.tv.access.settings.restrictedOption")}
                  </SelectItem>
                </SelectContent>
              </Select>
            </SettingFieldRow>
            {base.value.unrated_live_channel_count ? (
              <p className="text-muted-foreground max-w-xl py-3 text-[0.8125rem]">
                {t("web.admin.tv.access.settings.unrated", {
                  ...counted(base.value.unrated_live_channel_count),
                  link: (chunks) => (
                    <Link
                      className={cn("text-foreground underline", TOUCH_HIT_AREA)}
                      to="/admin/live/channels"
                    >
                      {chunks}
                    </Link>
                  ),
                })}
                {base.value.guide_rated_live_channel_count === 0 ? (
                  <span className="mt-1 block">
                    {t("web.admin.tv.access.settings.guideUnrated")}
                  </span>
                ) : null}
              </p>
            ) : null}
          </FieldGroup>
        ) : null}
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
        {base?.value.max_live_sources === undefined ? null : (
          <FieldGroup
            label={t("web.admin.tv.settings.sourceLimits")}
            dirty={SOURCE_LIMITS.some(({ field }) => edits[field] !== undefined)}
          >
            {SOURCE_LIMITS.map(({ field, max, label: name, description }) => {
              const id = `${limitsId}-${field}`;
              const text = edits[field];
              const invalid = text !== undefined && !wholeUpTo(text, max);
              return (
                <SettingFieldRow
                  key={field}
                  label={t(name)}
                  htmlFor={id}
                  dirty={text !== undefined}
                  description={t(description)}
                  descriptionId={id + "-description"}
                  status={
                    invalid ? (
                      <p id={id + "-error"} role="alert" className="text-destructive text-xs">
                        {t("web.admin.tv.settings.wholeRange", {
                          min: numberText(1),
                          max: numberText(max),
                        })}
                      </p>
                    ) : null
                  }
                >
                  <Input
                    id={id}
                    type="number"
                    min={1}
                    max={max}
                    step={1}
                    className={cn("border-muted-foreground/25", SETTINGS_NUMBER_WIDTH)}
                    value={text ?? String(base.value[field])}
                    disabled={saving}
                    aria-invalid={invalid}
                    aria-describedby={id + (invalid ? "-error" : "-description")}
                    onChange={(event) => stage({ [field]: event.target.value })}
                  />
                </SettingFieldRow>
              );
            })}
          </FieldGroup>
        )}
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
      <ConfirmDialog
        open={confirming}
        onOpenChange={setConfirming}
        title={t("web.admin.tv.access.settings.confirmTitle", { label })}
        description={
          counts.state === "ready"
            ? restrictText(t, label, counts.value)
            : counts.state === "loading"
              ? t("web.admin.tv.access.settings.counting", { label })
              : t("web.admin.tv.access.settings.countFailed", { label })
        }
        bullets={
          counts.state === "ready"
            ? {
                label: t("web.admin.tv.access.settings.keepLabel"),
                items: keepsText(t, counts.value),
              }
            : undefined
        }
        confirmLabel={
          counts.state === "failed"
            ? t("common.tryAgain")
            : t("web.admin.tv.access.settings.confirm")
        }
        variant="destructive"
        isPending={saving}
        confirmDisabled={counts.state === "loading"}
        className={TOUCH_TARGETS}
        onConfirm={(event) => {
          if (counts.state === "failed") {
            // Read the counts again and keep the question open.
            event.preventDefault();
            if (active) void readCounts(active.base.profileContext);
          } else void save();
        }}
      />
      <SaveBar
        dirtyCount={dirtyCount}
        onSave={requestSave}
        onDiscard={discard}
        isSaving={saving}
        canSave={canSave}
      />
    </div>
  );
}

/** Enabled accounts: all of them, those with an allowance, and administrators. */
type RestrictedCounts = NonNullable<AdminTvSettings["restricted_access"]> & { total: number };

/** What restricting does, the result first: how many accounts lose access. */
function restrictText(t: Translate, label: string, counts: RestrictedCounts) {
  const lost = Math.max(0, counts.total - counts.accounts - counts.administrators);
  if (lost === 0) return t("web.admin.tv.access.settings.loseNone", { label });
  return (
    <>
      {t("web.admin.tv.access.settings.lose", {
        ...counted(lost),
        total_text: counted(counts.total).count_text,
        label,
      })}{" "}
      {t("web.admin.tv.access.settings.loseSee", {
        // A tab of its own: the change staged here is not saved yet.
        link: (chunks) => (
          <Link
            className="text-foreground underline"
            to="/admin/users"
            target="_blank"
            rel="noreferrer"
          >
            {chunks}
          </Link>
        ),
      })}
    </>
  );
}

/**
 * Who keeps access, and what happens to those watching. The counts are of
 * allowances as configured, before any profile or channel rules.
 */
function keepsText(t: Translate, { accounts, administrators }: RestrictedCounts): string[] {
  return [
    ...(accounts > 0 ? [t("web.admin.tv.access.settings.keepPermission", counted(accounts))] : []),
    t("web.admin.tv.access.settings.keepAdmins", counted(administrators)),
    t("web.admin.tv.access.settings.cutOff"),
  ];
}
