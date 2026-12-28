import { useState } from "react";
import { Link } from "react-router";
import { toast } from "sonner";

import type { RequestSettings } from "@/api/types";
import { isRequestEditorConflict } from "@/api/v2/adminRequests";
import { readableErrorText } from "@/api/v2/request";
import { EditorConflict } from "@/components/admin/EditorConflict";
import { useStagedRequestPermissions } from "@/components/admin/useStagedRequestPermissions";
import { SettingsPageHeader } from "@/components/settings/SettingsPageHeader";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useAdminPluginInstallations } from "@/hooks/queries/admin/plugins";
import {
  useAdminRequestCapabilities,
  useRequestSettings,
  useUpdateRequestSettings,
} from "@/hooks/queries/admin/requests";
import { useAdminRequestSystem } from "@/hooks/queries/admin/requestSystem";
import { useReportUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { useT } from "@/i18n";
import { SaveBar } from "@/components/SaveBar";

import { FieldGroup } from "./FieldGroup";
import { RequestPermissionsGroup } from "./RequestPermissionsGroup";
import { RequestPluginSettingsGroup } from "./RequestPluginSettingsGroup";
import { RequestSystemGroup } from "./RequestSystemGroup";
import { RequestSystemRulesGroup } from "./RequestSystemRules";
import { SettingField, SettingFieldStatus } from "./SettingField";
import { useStagedDraft } from "./useStagedDraft";

interface GeneralDraft {
  requests_enabled: boolean;
  auto_approve: boolean;
  max_requests: string;
  window_days: string;
  /** Absent from servers without watchlist requests; the control hides. */
  watchlist_requests: boolean | undefined;
}

function generalDraft(settings: RequestSettings): GeneralDraft {
  return {
    requests_enabled: settings.requests_enabled,
    auto_approve: settings.global_auto_approval_enabled,
    max_requests: String(settings.global_max_requests),
    window_days: String(settings.global_window_days),
    watchlist_requests: settings.watchlist_requests,
  };
}

function generalChanges(draft: GeneralDraft, base: GeneralDraft): number {
  return (Object.keys(draft) as (keyof GeneralDraft)[]).filter((key) => draft[key] !== base[key])
    .length;
}

function wholeNumber(value: string, min: number): number | null {
  const trimmed = value.trim();
  if (trimmed === "") return null;
  const n = Number(trimmed);
  return Number.isInteger(n) && n >= min ? n : null;
}

/** Help text for the General group's defaults that groups and accounts can override. */
function OverridableDefault() {
  const t = useT();
  return (
    <>
      {t("web.admin.settings.requests.general.overridableDefault", {
        link: (chunks) => (
          <Link to="/admin/access-groups" className="text-foreground underline underline-offset-2">
            {chunks}
          </Link>
        ),
      })}
    </>
  );
}

function PageSkeleton() {
  const t = useT();
  return (
    <div
      className="space-y-6"
      role="status"
      aria-label={t("web.admin.settings.requests.page.loading")}
    >
      <Skeleton className="h-8 w-48" />
      <Skeleton className="h-40 w-full" />
      <Skeleton className="h-40 w-full" />
      <span className="sr-only">{t("web.admin.settings.requests.page.loading")}</span>
    </div>
  );
}

export default function RequestsSettings() {
  const t = useT();
  const capabilities = useAdminRequestCapabilities();
  if (capabilities.isLoading) return <PageSkeleton />;
  if (!capabilities.data?.available || !capabilities.data.guarded_configuration) {
    return (
      <div className="flex flex-col gap-7">
        <SettingsPageHeader title={t("web.admin.settings.requests.page.title")} />
        <p className="text-muted-foreground text-sm">
          {t("web.admin.settings.requests.page.unavailable")}
        </p>
      </div>
    );
  }
  return <RequestsSettingsContent />;
}

function RequestsSettingsContent() {
  const t = useT();
  const settingsQuery = useRequestSettings();
  const installationsQuery = useAdminPluginInstallations();
  const updateSettings = useUpdateRequestSettings();
  const systemQuery = useAdminRequestSystem();
  const system = systemQuery.data;
  const plugin = system?.active ?? undefined;
  const permissions = useStagedRequestPermissions(plugin, { kind: "server" });

  const general = useStagedDraft(settingsQuery.data, generalDraft, generalChanges);
  const [generalConflict, setGeneralConflict] = useState(false);
  const [saving, setSaving] = useState(false);

  // A limit of 0 lets only accounts with their own limit request.
  const maxRequests = general.draft ? wholeNumber(general.draft.max_requests, 0) : null;
  const windowDays = general.draft ? wholeNumber(general.draft.window_days, 1) : null;
  const baseGeneral = general.base ? generalDraft(general.base) : undefined;
  const maxInvalid =
    maxRequests === null && general.draft?.max_requests !== baseGeneral?.max_requests;
  const windowInvalid =
    windowDays === null && general.draft?.window_days !== baseGeneral?.window_days;

  // What a permission that follows these settings comes to, edits included.
  const generalNow = general.base &&
    general.draft && {
      ...general.base,
      global_auto_approval_enabled: general.draft.auto_approve,
      global_max_requests: maxRequests ?? general.base.global_max_requests,
      global_window_days: windowDays ?? general.base.global_window_days,
    };

  const dirtyCount = general.changes + permissions.changes;
  useReportUnsavedChanges(dirtyCount > 0);
  const saveable =
    dirtyCount > 0 && !generalConflict && !maxInvalid && !windowInvalid && !permissions.blocked;

  function editGeneral(change: Partial<GeneralDraft>) {
    general.update((current) => ({ ...current, ...change }));
  }

  async function saveGeneral() {
    const { base, draft } = general;
    if (!base || !draft || general.changes === 0 || generalConflict) return;
    if (maxInvalid || windowInvalid) return;
    try {
      const saved = await updateSettings.mutateAsync({
        requests_enabled: draft.requests_enabled,
        global_auto_approval_enabled: draft.auto_approve,
        // An untouched stored value is sent back as it is, even one the
        // controls would not offer.
        global_max_requests: maxRequests ?? base.global_max_requests,
        global_window_days: windowDays ?? base.global_window_days,
        watchlist_requests: draft.watchlist_requests,
        updated_at: base.updated_at,
        etag: base.etag,
      });
      general.adopt(saved);
    } catch (error) {
      if (isRequestEditorConflict(error)) setGeneralConflict(true);
    }
  }

  async function savePermissions() {
    if (permissions.changes === 0) return;
    try {
      // A conflict shows its own notice at the fields.
      await permissions.save();
    } catch (error) {
      const reason = readableErrorText(error, "");
      toast.error(
        reason
          ? t("web.admin.settings.requests.permissions.saveFailed", { reason })
          : t("web.requests.permissions.household.saveFailed"),
      );
    }
  }

  // General settings and permissions save together. Rules and plugin selection save separately.
  async function saveAll() {
    setSaving(true);
    try {
      await Promise.all([saveGeneral(), savePermissions()]);
    } finally {
      setSaving(false);
    }
  }

  // A discarded draft goes back to its record and then, being clean, follows
  // the query to whatever is newest, so a conflict it hit no longer applies.
  function discardAll() {
    general.reset();
    setGeneralConflict(false);
    permissions.discard();
  }

  async function reloadGeneral() {
    const result = await settingsQuery.refetch();
    if (result.data && !result.isError) {
      general.adopt(result.data);
      setGeneralConflict(false);
    } else {
      toast.error(
        result.error instanceof Error
          ? t("web.admin.settings.requests.page.reloadFailedReason", {
              error: result.error.message,
            })
          : t("web.admin.settings.requests.page.reloadFailed"),
      );
    }
  }

  if (systemQuery.isPending) return <PageSkeleton />;
  if (!system || !plugin) {
    return (
      <div className="space-y-4">
        <SettingsPageHeader title={t("web.admin.settings.requests.page.title")} />
        <p role="alert">{t("web.admin.settings.requests.general.loadFailed")}</p>
        <Button variant="outline" onClick={() => void systemQuery.refetch()}>
          {t("common.retry")}
        </Button>
      </div>
    );
  }

  const pluginName =
    system.available.find(
      (option) =>
        option.plugin_id === plugin.plugin_id && option.capability_id === plugin.capability_id,
    )?.name ?? plugin.plugin_id;
  const pluginInstallation = installationsQuery.data?.find(
    (installation) =>
      installation.plugin_id === plugin.plugin_id && installation.global_config_schema.length > 0,
  );
  const draft = general.draft;

  return (
    <div className="flex h-full flex-col">
      <SettingsPageHeader
        title={t("web.admin.settings.requests.page.title")}
        className="mb-8"
        actions={
          <Button asChild variant="outline" size="sm">
            <Link to="/admin/requests">{t("web.admin.settings.requests.page.queue")}</Link>
          </Button>
        }
      />

      <div className="flex-1 space-y-5">
        <RequestSystemGroup system={system} settingsShown={pluginInstallation !== undefined} />
        {pluginInstallation ? (
          <RequestPluginSettingsGroup
            key={pluginInstallation.id}
            installation={pluginInstallation}
          />
        ) : null}
        <RequestSystemRulesGroup
          key={`${plugin.plugin_id}/${plugin.capability_id}`}
          system={plugin}
          plugin={pluginName}
          requestsEnabled={general.base?.requests_enabled}
        />
        {/* Locked while the save bar is saving: a save adopts what the server
            returned, which would drop an edit made in the meantime. */}
        <fieldset disabled={saving} className="min-w-0">
          <FieldGroup
            label={t("web.admin.settings.requests.general.label")}
            dirty={general.changes > 0}
          >
            {settingsQuery.isLoading ? (
              <div className="space-y-2 py-3.5">
                <Skeleton className="h-9 w-full" />
                <Skeleton className="h-9 w-full" />
              </div>
            ) : !draft || !baseGeneral ? (
              <p className="text-destructive py-3.5 text-sm">
                {t("web.admin.settings.requests.general.loadFailed")}
              </p>
            ) : (
              <>
                <SettingField
                  label={t("web.admin.settings.requests.general.allowRequests")}
                  type="toggle"
                  description={t("web.admin.settings.requests.general.allowRequestsDescription")}
                  value={String(draft.requests_enabled)}
                  onChange={(value) => editGeneral({ requests_enabled: value === "true" })}
                  dirty={draft.requests_enabled !== baseGeneral.requests_enabled}
                />
                <SettingField
                  label={t("web.admin.settings.requests.general.approval")}
                  type="select"
                  options={[
                    { value: "auto", label: t("web.admin.settings.requests.general.approvalAuto") },
                    {
                      value: "admin",
                      label: t("web.admin.settings.requests.general.approvalAdmin"),
                    },
                  ]}
                  description={<OverridableDefault />}
                  value={draft.auto_approve ? "auto" : "admin"}
                  onChange={(value) => editGeneral({ auto_approve: value === "auto" })}
                  dirty={draft.auto_approve !== baseGeneral.auto_approve}
                />
                <SettingField
                  label={t("web.admin.settings.requests.general.requestLimit")}
                  type="number"
                  unit={t("web.admin.settings.requests.general.requestLimitUnit")}
                  description={
                    <>
                      {t("web.admin.settings.requests.general.requestLimitDescription")}{" "}
                      <OverridableDefault />
                    </>
                  }
                  value={draft.max_requests}
                  onChange={(value) => editGeneral({ max_requests: value })}
                  dirty={draft.max_requests !== baseGeneral.max_requests}
                  status={
                    maxInvalid ? (
                      <SettingFieldStatus tone="warn">
                        {t("web.admin.settings.requests.general.requestLimitInvalid")}
                      </SettingFieldStatus>
                    ) : undefined
                  }
                />
                <SettingField
                  label={t("web.admin.settings.requests.general.limitWindow")}
                  type="number"
                  unit={t("web.admin.settings.requests.general.limitWindowUnit")}
                  value={draft.window_days}
                  onChange={(value) => editGeneral({ window_days: value })}
                  dirty={draft.window_days !== baseGeneral.window_days}
                  status={
                    windowInvalid ? (
                      <SettingFieldStatus tone="warn">
                        {t("web.admin.settings.requests.general.limitWindowInvalid")}
                      </SettingFieldStatus>
                    ) : undefined
                  }
                />
                {draft.watchlist_requests !== undefined ? (
                  <SettingField
                    label={t("web.admin.settings.requests.general.watchlist")}
                    type="toggle"
                    description={t("web.admin.settings.requests.general.watchlistDescription")}
                    value={String(draft.watchlist_requests)}
                    onChange={(value) => editGeneral({ watchlist_requests: value === "true" })}
                    dirty={draft.watchlist_requests !== baseGeneral.watchlist_requests}
                  />
                ) : null}
                {generalConflict ? (
                  <div className="py-3.5">
                    <EditorConflict onReload={reloadGeneral} />
                  </div>
                ) : null}
              </>
            )}
          </FieldGroup>
        </fieldset>

        <RequestPermissionsGroup system={plugin} staged={permissions} general={generalNow} />
      </div>

      <SaveBar
        dirtyCount={dirtyCount}
        onSave={() => void saveAll()}
        onDiscard={discardAll}
        isSaving={saving}
        canSave={saveable}
      />
    </div>
  );
}
