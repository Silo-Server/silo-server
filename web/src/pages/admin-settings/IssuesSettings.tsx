import { useState } from "react";
import { Link } from "react-router";
import { Plus } from "lucide-react";
import { toast } from "sonner";

import {
  isIssueEditConflict,
  type AdminIssueSettings,
  type IssueTrackerConnection,
  type IssueTrackerKind,
} from "@/api/v2/adminIssues";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { EditorConflict } from "@/components/admin/EditorConflict";
import { SaveBar } from "@/components/SaveBar";
import { SettingsPageHeader } from "@/components/settings/SettingsPageHeader";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { PathText } from "@/components/PathText";
import { Dialog, DialogContent } from "@/components/ui/dialog";
import { Skeleton } from "@/components/ui/skeleton";
import {
  useAdminIssueSettings,
  useDeleteIssueTrackerConnection,
  useIssueTrackerConnections,
  useIssueTrackerKinds,
  useTestIssueTrackerConnection,
  useUpdateAdminIssueSettings,
} from "@/hooks/queries/admin/issues";
import { useReportUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatRelativeTime } from "@/lib/date";
import { issueCategoryLabel } from "@/lib/issueText";

import { FieldGroup } from "./FieldGroup";
import { IssueTrackerConnectionEditor } from "./IssueTrackerConnectionEditor";
import { trackerKindKey } from "./issueTrackerModel";
import { SettingField } from "./SettingField";
import { useStagedDraft } from "./useStagedDraft";

/** "" keeps new problems in Silo. */
interface GeneralDraft {
  enabled: boolean;
  destination: string;
}

const SILO_ONLY = "silo";

function generalDraft(settings: AdminIssueSettings): GeneralDraft {
  return { enabled: settings.enabled, destination: settings.active_tracker_connection_id ?? "" };
}

function generalChanges(draft: GeneralDraft, base: GeneralDraft): number {
  return (Object.keys(draft) as (keyof GeneralDraft)[]).filter((key) => draft[key] !== base[key])
    .length;
}

/**
 * Settings → Issues: whether people can report issues, where new
 * issues go, and the issue tracker connections they can go to.
 */
export default function IssuesSettings() {
  const t = useT();
  const settingsQuery = useAdminIssueSettings();
  const connectionsQuery = useIssueTrackerConnections();
  const kindsQuery = useIssueTrackerKinds();
  const updateSettings = useUpdateAdminIssueSettings();
  const general = useStagedDraft(settingsQuery.data, generalDraft, generalChanges);
  const [conflict, setConflict] = useState(false);
  const [saving, setSaving] = useState(false);
  useReportUnsavedChanges(general.changes > 0);

  const connections = connectionsQuery.data ?? [];
  const draft = general.draft;
  const base = general.base ? generalDraft(general.base) : undefined;

  async function save() {
    const { base: record, draft: staged } = general;
    if (!record || !staged || general.changes === 0 || conflict) return;
    setSaving(true);
    try {
      const saved = await updateSettings.mutateAsync({
        etag: record.etag,
        enabled: staged.enabled,
        active_tracker_connection_id: staged.destination,
      });
      general.adopt(saved);
      toast.success(t("web.admin.issues.settings.saved"));
    } catch (error) {
      if (isIssueEditConflict(error)) setConflict(true);
      else
        toast.error(
          error instanceof Error ? error.message : t("web.admin.issues.settings.saveFailed"),
        );
    } finally {
      setSaving(false);
    }
  }

  async function reload() {
    const result = await settingsQuery.refetch();
    if (result.data && !result.isError) {
      general.adopt(result.data);
      setConflict(false);
    }
  }

  return (
    <div className="flex h-full flex-col">
      <SettingsPageHeader
        title={t("web.admin.issues.settings.title")}
        className="mb-8"
        actions={
          <Button asChild variant="outline" size="sm">
            <Link to="/admin/issues">{t("web.admin.issues.settings.queueLink")}</Link>
          </Button>
        }
      />
      <div className="flex-1 space-y-5">
        <fieldset disabled={saving} className="min-w-0">
          <FieldGroup
            label={t("web.admin.issues.settings.general.label")}
            dirty={general.changes > 0}
          >
            {settingsQuery.isLoading ? (
              <div className="space-y-2 py-3.5">
                <Skeleton className="h-9 w-full" />
                <Skeleton className="h-9 w-full" />
              </div>
            ) : !draft || !base ? (
              <p className="text-destructive py-3.5 text-sm">
                {t("web.admin.issues.settings.loadFailed")}
              </p>
            ) : (
              <>
                <SettingField
                  label={t("web.admin.issues.settings.general.enabled")}
                  type="toggle"
                  description={t("web.admin.issues.settings.general.enabledDescription")}
                  value={String(draft.enabled)}
                  onChange={(value) =>
                    general.update((current) => ({ ...current, enabled: value === "true" }))
                  }
                  dirty={draft.enabled !== base.enabled}
                />
                <SettingField
                  label={t("web.admin.issues.settings.general.destination")}
                  type="select"
                  description={t("web.admin.issues.settings.general.destinationDescription")}
                  options={[
                    { value: SILO_ONLY, label: t("web.admin.issues.settings.general.siloOnly") },
                    ...connections.map((connection) => ({
                      value: connection.id,
                      label: connection.enabled
                        ? connection.name
                        : t("web.admin.issues.settings.general.connectionOff", {
                            name: connection.name,
                          }),
                    })),
                  ]}
                  value={draft.destination || SILO_ONLY}
                  onChange={(value) =>
                    general.update((current) => ({
                      ...current,
                      destination: value === SILO_ONLY ? "" : value,
                    }))
                  }
                  dirty={draft.destination !== base.destination}
                />
                {conflict ? (
                  <div className="py-3.5">
                    <EditorConflict onReload={reload} />
                  </div>
                ) : null}
              </>
            )}
          </FieldGroup>
        </fieldset>

        <TrackerConnectionsGroup
          connections={connections}
          loading={connectionsQuery.isLoading}
          error={connectionsQuery.isError && !connectionsQuery.data}
          kinds={kindsQuery.data ?? []}
          kindsLoading={kindsQuery.isLoading}
          reportingEnabled={base?.enabled === true}
          savedDestination={base?.destination}
          stagedDestination={draft?.destination}
        />
      </div>
      <SaveBar
        dirtyCount={general.changes}
        onSave={() => void save()}
        onDiscard={() => {
          general.reset();
          setConflict(false);
        }}
        isSaving={saving}
        canSave={general.changes > 0 && !conflict}
      />
    </div>
  );
}

/** The tracker type and address under a connection's name; nothing when both are empty. */
function TrackerKindLine({ kind, baseUrl }: { kind: string | null; baseUrl?: string | null }) {
  if (!kind && !baseUrl) return null;
  return (
    <p className="text-muted-foreground truncate text-xs">
      {kind}
      {kind && baseUrl ? <>{" · "}</> : null}
      {baseUrl ? (
        <span dir="ltr">
          <PathText path={baseUrl} />
        </span>
      ) : null}
    </p>
  );
}

/**
 * Whether new issues go to a connection, as saved. A choice that isn't saved
 * yet is named as such; nothing shows while the settings are unknown.
 */
function TrackerDestinationNote({
  connection,
  saved,
  staged,
}: {
  connection: IssueTrackerConnection;
  saved: string | undefined;
  staged: string | undefined;
}) {
  const t = useT();
  if (saved === undefined) return null;
  const isSaved = connection.id === saved;
  // The server refuses a disabled tracker as a new choice; only the saved one
  // can stay chosen while it is off.
  if (!isSaved && !connection.enabled) {
    return (
      <p className="text-muted-foreground text-xs">
        {t("web.admin.issues.trackers.notDestinationOff")}
      </p>
    );
  }
  if (!isSaved && connection.id !== staged) {
    return (
      <p className="text-muted-foreground text-xs">
        {t("web.admin.issues.trackers.notDestination")}
      </p>
    );
  }
  return (
    <div className="text-muted-foreground space-y-0.5 text-xs">
      {!isSaved ? <p>{t("web.admin.issues.trackers.destinationUnsaved")}</p> : null}
      {connection.categories.length > 0 ? (
        <p>
          {t("web.admin.issues.trackers.editor.categoriesNote", {
            categories: joinList(
              connection.categories.map((category) => issueCategoryLabel(category)),
            ),
          })}
        </p>
      ) : null}
      {!connection.enabled ? <p>{t("web.admin.issues.trackers.destinationOff")}</p> : null}
    </div>
  );
}

function TrackerConnectionsGroup({
  connections,
  loading,
  error,
  kinds,
  kindsLoading,
  reportingEnabled,
  savedDestination,
  stagedDestination,
}: {
  connections: IssueTrackerConnection[];
  loading: boolean;
  error: boolean;
  kinds: IssueTrackerKind[];
  kindsLoading: boolean;
  reportingEnabled: boolean;
  /** The connection new issues go to: "" for Silo only, undefined while unknown. */
  savedDestination: string | undefined;
  /** The picker's current choice, saved or not. */
  stagedDestination: string | undefined;
}) {
  const t = useT();
  const [editing, setEditing] = useState<"new" | string | null>(null);
  const [newKey, setNewKey] = useState(0);
  const [deleting, setDeleting] = useState<IssueTrackerConnection | null>(null);
  const remove = useDeleteIssueTrackerConnection();
  const test = useTestIssueTrackerConnection();
  const noPlugin = !kindsLoading && kinds.length === 0;
  const editingConnection =
    editing && editing !== "new"
      ? connections.find((connection) => connection.id === editing)
      : undefined;
  // The tracker type under a connection's name: left out when it would repeat
  // the name, and a plain notice (not the plugin's id) when its plugin is gone.
  const kindName = (connection: IssueTrackerConnection): string | null => {
    if (kindsLoading) return null;
    const kind = kinds.find((kind) => trackerKindKey(kind) === trackerKindKey(connection));
    if (!kind) return t("web.admin.issues.trackers.pluginUnavailable");
    return kind.display_name.trim() === connection.name.trim() ? null : kind.display_name;
  };

  return (
    <FieldGroup
      label={t("web.admin.issues.trackers.label")}
      description={t("web.admin.issues.trackers.description")}
      actions={
        <Button
          type="button"
          size="sm"
          variant="outline"
          disabled={noPlugin || kindsLoading}
          onClick={() => {
            setNewKey((key) => key + 1);
            setEditing("new");
          }}
        >
          <Plus aria-hidden="true" />
          {t("web.admin.issues.trackers.add")}
        </Button>
      }
    >
      <div className="py-3.5">
        {loading ? (
          <Skeleton className="h-16 w-full" />
        ) : error ? (
          <p className="text-destructive text-sm">{t("web.admin.issues.trackers.loadFailed")}</p>
        ) : noPlugin && connections.length === 0 ? (
          <p className="text-muted-foreground text-sm">
            {t("web.admin.issues.trackers.noPlugin", {
              link: (chunks) => (
                <Link to="/admin/plugins" className="text-foreground underline underline-offset-2">
                  {chunks}
                </Link>
              ),
            })}
          </p>
        ) : connections.length === 0 ? (
          <p className="text-muted-foreground text-sm">{t("web.admin.issues.trackers.empty")}</p>
        ) : (
          <ul className="divide-border divide-y">
            {connections.map((connection) => (
              <li key={connection.id} className="flex flex-wrap items-center gap-3 py-3">
                <div className="min-w-0 flex-1 space-y-0.5">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="truncate text-sm font-medium" dir="auto">
                      {connection.name}
                    </span>
                    {reportingEnabled && connection.id === savedDestination ? (
                      <Badge>{t("web.admin.issues.trackers.active")}</Badge>
                    ) : null}
                    {!connection.enabled ? (
                      <Badge variant="outline">{t("web.admin.issues.trackers.off")}</Badge>
                    ) : null}
                  </div>
                  <TrackerKindLine kind={kindName(connection)} baseUrl={connection.base_url} />
                  <TrackerDestinationNote
                    connection={connection}
                    saved={savedDestination}
                    staged={stagedDestination}
                  />
                  {connection.last_check_at ? (
                    <p
                      className={
                        connection.last_check_ok === false
                          ? "text-destructive text-xs"
                          : "text-muted-foreground text-xs"
                      }
                    >
                      {connection.last_check_ok === false
                        ? t("web.admin.issues.trackers.checkFailed", {
                            when: formatRelativeTime(connection.last_check_at) ?? "",
                            message: connection.last_check_message ?? "",
                          })
                        : t("web.admin.issues.trackers.checkPassed", {
                            when: formatRelativeTime(connection.last_check_at) ?? "",
                          })}
                    </p>
                  ) : null}
                </div>
                <div className="flex shrink-0 gap-1">
                  <Button
                    size="sm"
                    variant="ghost"
                    disabled={test.isPending}
                    onClick={() => test.mutate(connection.id)}
                  >
                    {t("web.admin.issues.trackers.test")}
                  </Button>
                  <Button size="sm" variant="ghost" onClick={() => setEditing(connection.id)}>
                    {t("web.admin.issues.trackers.edit")}
                  </Button>
                  <Button
                    size="sm"
                    variant="ghost"
                    className="text-destructive"
                    onClick={() => setDeleting(connection)}
                  >
                    {t("web.admin.issues.trackers.delete")}
                  </Button>
                </div>
              </li>
            ))}
          </ul>
        )}
      </div>

      <Dialog
        open={editing !== null && (editing === "new" || editingConnection !== undefined)}
        onOpenChange={(open) => {
          if (!open) setEditing(null);
        }}
      >
        <DialogContent className="sm:max-w-2xl">
          {editing === "new" ? (
            <IssueTrackerConnectionEditor
              key={`new-${newKey}`}
              source={null}
              kinds={kinds}
              onDone={() => setEditing(null)}
            />
          ) : editingConnection ? (
            <IssueTrackerConnectionEditor
              // Keyed by id alone: a newer revision must not throw away edits;
              // the save's 412 reports it instead.
              key={editingConnection.id}
              source={editingConnection}
              kinds={kinds}
              onDone={() => setEditing(null)}
            />
          ) : null}
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={deleting !== null}
        onOpenChange={(open) => {
          if (!open) setDeleting(null);
        }}
        title={t("web.admin.issues.trackers.deleteConfirm.title")}
        description={t("web.admin.issues.trackers.deleteConfirm.description", {
          name: deleting?.name ?? "",
        })}
        confirmLabel={t("web.admin.issues.trackers.delete")}
        variant="destructive"
        isPending={remove.isPending}
        onConfirm={() => {
          if (!deleting) return;
          remove.mutate(
            { id: deleting.id, etag: deleting.etag },
            { onSuccess: () => setDeleting(null) },
          );
        }}
      />
    </FieldGroup>
  );
}
