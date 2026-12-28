import { useId, useMemo, useState } from "react";

import type { PluginConfigSchema } from "@/api/types";
import {
  isIssueEditConflict,
  issueTrackerFieldErrors,
  type IssueTrackerConnection,
  type IssueTrackerKind,
} from "@/api/v2/adminIssues";
import { V2ProblemError } from "@/api/v2/request";
import { EditorConflict } from "@/components/admin/EditorConflict";
import { adminFormForConfigSchema } from "@/components/admin/plugins/configSchemaAdminForm";
import { SavedSecretsList } from "@/components/admin/plugins/SavedSecrets";
import { SchemaForm } from "@/components/admin/plugins/SchemaForm";
import {
  buildSchemaValues,
  parseFieldTypes,
  withSavedSecrets,
} from "@/components/admin/plugins/schemaFormUtils";
import { Button } from "@/components/ui/button";
import { DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { useSaveIssueTrackerConnection } from "@/hooks/queries/admin/issues";
import { useAdminPluginInstallations } from "@/hooks/queries/admin/plugins";
import { useRequestIntegrations } from "@/hooks/queries/admin/requests";
import { useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { issueCategoryLabel } from "@/lib/issueText";
import { trackerKindKey } from "./issueTrackerModel";

const NO_REQUEST_SERVER = "none";
const NO_SECRETS: string[] = [];
// A URL's shape, the same in every language.
const URL_PLACEHOLDER = "https://";

function FieldError({ children }: { children?: string }) {
  return children ? <p className="text-destructive text-xs">{children}</p> : null;
}

/**
 * Adds or edits one issue tracker connection: the tracker kind (fixed once
 * created), a name, where it is and its key (or a request server of the same
 * plugin to borrow them from), and the plugin's own settings.
 */
export function IssueTrackerConnectionEditor({
  source,
  kinds,
  onDone,
}: {
  source: IssueTrackerConnection | null;
  kinds: IssueTrackerKind[];
  onDone: () => void;
}) {
  const t = useT();
  const ids = { kind: useId(), name: useId(), url: useId(), key: useId(), server: useId() };
  const matchId = useId();
  const relayId = useId();
  const showId = useId();
  const enabledId = useId();
  const save = useSaveIssueTrackerConnection();
  const installations = useAdminPluginInstallations();
  const requestServers = useRequestIntegrations();

  const [kindKey, setKindKey] = useState(() =>
    source ? trackerKindKey(source) : kinds[0] ? trackerKindKey(kinds[0]) : "",
  );
  // The version this draft was loaded from: a refetch while the dialog is
  // open must not let the save overwrite someone else's newer change.
  const [etag] = useState(source?.etag);
  const [name, setName] = useState(source?.name ?? "");
  const [baseURL, setBaseURL] = useState(source?.base_url ?? "");
  const [apiKey, setAPIKey] = useState("");
  // Secret settings are never returned: a saved one is left blank, which keeps
  // it, unless it is entered again or cleared.
  const [config, setConfig] = useState<Record<string, unknown>>(source?.config ?? {});
  // An update sends the settings only once they are edited, so a save that
  // only renames the connection or turns it off doesn't need its plugin.
  const [configEdited, setConfigEdited] = useState(false);
  const savedSecrets = source?.secret_config_set ?? NO_SECRETS;
  const [clearing, setClearing] = useState<Set<string>>(new Set());
  const [requestServer, setRequestServer] = useState(
    source?.request_integration_id || NO_REQUEST_SERVER,
  );
  const [matchByEmail, setMatchByEmail] = useState(source?.match_by_email ?? false);
  const [relayComments, setRelayComments] = useState(source?.relay_comments ?? false);
  const [showTrackerMessages, setShowTrackerMessages] = useState(
    source?.show_tracker_messages ?? false,
  );
  const [enabled, setEnabled] = useState(source?.enabled ?? true);
  const [schemaValid, setSchemaValid] = useState(true);
  const [conflict, setConflict] = useState(false);

  const kind = kinds.find((candidate) => trackerKindKey(candidate) === kindKey);
  const savedPlaceholder = t("web.admin.plugins.configForm.savedSecretPlaceholder");
  const descriptor = useMemo(() => {
    const form = kind?.connection_schema
      ? adminFormForConfigSchema(kind.connection_schema as unknown as PluginConfigSchema)
      : null;
    return form ? withSavedSecrets(form, savedSecrets, savedPlaceholder) : null;
  }, [kind, savedSecrets, savedPlaceholder]);
  const fieldTypes = useMemo(() => parseFieldTypes(kind?.connection_schema?.json_schema), [kind]);

  // The form keeps numbers as text, so settings go out typed as the schema
  // declares. On an update an emptied setting goes out as null, which removes
  // it so the plugin's default applies; a blank secret is left out and kept.
  function settingsToSend() {
    if (!descriptor) return config;
    const typed = buildSchemaValues(descriptor, config, fieldTypes, { explicitClears: !!source });
    return Object.fromEntries(
      Object.entries(typed).map(([key, value]) => [key, value === "" ? null : value]),
    );
  }

  // Request servers of the same plugin: only those can lend a URL and key.
  const pluginByInstallation = useMemo(
    () => new Map((installations.data ?? []).map((entry) => [String(entry.id), entry.plugin_id])),
    [installations.data],
  );
  const borrowable = (requestServers.data ?? []).filter(
    (server) =>
      kind !== undefined &&
      server.installation_id != null &&
      pluginByInstallation.get(server.installation_id) === kind.plugin_id,
  );
  const borrowing = requestServer !== NO_REQUEST_SERVER;

  const fieldErrors = save.error ? issueTrackerFieldErrors(save.error) : {};
  const configErrors = Object.fromEntries(
    Object.entries(fieldErrors)
      .filter(([key]) => key.startsWith("config."))
      .map(([key, value]) => [key.slice("config.".length), value]),
  );
  // The plugin's own form error comes back at "body"; without one, a failure
  // with no field to point at shows its message.
  const pluginFormError =
    save.error instanceof V2ProblemError
      ? save.error.problem.errors?.find((error) => error.location === "body")?.detail
      : undefined;
  const formError =
    !save.error || isIssueEditConflict(save.error)
      ? null
      : (pluginFormError ??
        (Object.keys(fieldErrors).length === 0
          ? save.error instanceof Error
            ? save.error.message
            : t("web.admin.issues.trackers.editor.saveFailed")
          : null));

  // A save that leaves the settings alone sends none, so it needs neither the
  // plugin's form nor the plugin: an existing connection can be renamed or
  // turned off while its plugin is gone or its settings no longer fit.
  const sendsSettings = !source || configEdited || clearing.size > 0;
  const needsURL =
    kind !== undefined && !borrowing && !kind.base_url_optional && baseURL.trim() === "";
  const needsKey =
    kind !== undefined &&
    !borrowing &&
    !kind.api_key_optional &&
    apiKey.trim() === "" &&
    !source?.api_key_set;
  const canSave =
    (kind !== undefined || !sendsSettings) &&
    name.trim() !== "" &&
    !needsURL &&
    !needsKey &&
    (schemaValid || !sendsSettings) &&
    !conflict &&
    !save.isPending;

  function submit() {
    if (!canSave) return;
    const common = {
      name: name.trim(),
      ...(!source || configEdited ? { config: settingsToSend() } : {}),
      ...(source && clearing.size > 0 ? { clear_secrets: [...clearing] } : {}),
      // Without the plugin's flags, the stored choice stays as it is.
      ...(kind ? { match_by_email: kind.matches_reporters_by_email ? matchByEmail : false } : {}),
      ...(kind
        ? {
            relay_comments: kind.relays_messages ? relayComments : false,
            show_tracker_messages: kind.relays_messages ? showTrackerMessages : false,
          }
        : {}),
      enabled,
      ...(borrowing
        ? { request_integration_id: requestServer }
        : {
            // An empty string stops borrowing from a request server.
            ...(source?.request_integration_id ? { request_integration_id: "" } : {}),
            base_url: baseURL.trim(),
            // A blank key keeps the stored one.
            ...(apiKey.trim() ? { api_key: apiKey.trim() } : {}),
          }),
    };
    if (!source && !kind) return;
    save.mutate(
      source
        ? { mode: "update", id: source.id, etag: etag ?? source.etag, body: common }
        : {
            mode: "create",
            body: { ...common, plugin_id: kind!.plugin_id, capability_id: kind!.capability_id },
          },
      {
        onSuccess: onDone,
        onError: (error) => {
          if (isIssueEditConflict(error)) setConflict(true);
        },
      },
    );
  }

  return (
    <form
      className="grid gap-5"
      onSubmit={(event) => {
        event.preventDefault();
        submit();
      }}
    >
      <DialogHeader>
        <DialogTitle>
          {source
            ? t("web.admin.issues.trackers.editor.editTitle")
            : t("web.admin.issues.trackers.editor.addTitle")}
        </DialogTitle>
        <DialogDescription>
          {kind?.description || t("web.admin.issues.trackers.editor.description")}
        </DialogDescription>
      </DialogHeader>

      <div className="grid gap-4">
        <div className="grid gap-2">
          <Label htmlFor={ids.kind}>{t("web.admin.issues.trackers.editor.kind")}</Label>
          <Select
            value={kindKey}
            disabled={source !== null}
            onValueChange={(value) => {
              // Everything typed belongs to the tracker it was typed for.
              setKindKey(value);
              setConfig({});
              setRequestServer(NO_REQUEST_SERVER);
              setBaseURL("");
              setAPIKey("");
            }}
          >
            <SelectTrigger id={ids.kind} className="w-full">
              <SelectValue placeholder={t("web.admin.issues.trackers.editor.kindPlaceholder")} />
            </SelectTrigger>
            <SelectContent>
              {kinds.map((candidate) => (
                <SelectItem key={trackerKindKey(candidate)} value={trackerKindKey(candidate)}>
                  {candidate.display_name}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          {source && !kind ? (
            <p className="text-muted-foreground text-xs">
              {t("web.admin.issues.trackers.editor.kindMissing", { plugin: source.plugin_id })}
            </p>
          ) : null}
        </div>

        <div className="grid gap-2">
          <Label htmlFor={ids.name}>{t("web.admin.issues.trackers.editor.name")}</Label>
          <Input
            id={ids.name}
            value={name}
            dir="auto"
            onChange={(event) => setName(event.target.value)}
          />
          <FieldError>{fieldErrors.name}</FieldError>
        </div>

        {borrowable.length > 0 || borrowing ? (
          <div className="grid gap-2">
            <Label htmlFor={ids.server}>
              {t("web.admin.issues.trackers.editor.requestServer")}
            </Label>
            <Select value={requestServer} onValueChange={setRequestServer}>
              <SelectTrigger id={ids.server} className="w-full">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value={NO_REQUEST_SERVER}>
                  {t("web.admin.issues.trackers.editor.requestServerNone")}
                </SelectItem>
                {borrowable.map((server) => (
                  <SelectItem key={server.id} value={server.id}>
                    {server.name}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <p className="text-muted-foreground text-xs">
              {t("web.admin.issues.trackers.editor.requestServerDescription")}
            </p>
            <FieldError>{fieldErrors.request_integration_id}</FieldError>
          </div>
        ) : null}

        {!borrowing ? (
          <>
            <div className="grid gap-2">
              <Label htmlFor={ids.url}>
                {kind?.base_url_optional
                  ? t("web.admin.issues.trackers.editor.urlOptional")
                  : t("web.admin.issues.trackers.editor.url")}
              </Label>
              <Input
                id={ids.url}
                value={baseURL}
                dir="ltr"
                inputMode="url"
                placeholder={URL_PLACEHOLDER}
                onChange={(event) => setBaseURL(event.target.value)}
              />
              <FieldError>{fieldErrors.base_url}</FieldError>
            </div>
            <div className="grid gap-2">
              <Label htmlFor={ids.key}>
                {kind?.api_key_optional
                  ? t("web.admin.issues.trackers.editor.apiKeyOptional")
                  : t("web.admin.issues.trackers.editor.apiKey")}
              </Label>
              <Input
                id={ids.key}
                type="password"
                autoComplete="new-password"
                value={apiKey}
                dir={apiKey ? "ltr" : undefined}
                placeholder={
                  source?.api_key_set ? t("web.admin.issues.trackers.editor.apiKeyStored") : ""
                }
                onChange={(event) => setAPIKey(event.target.value)}
              />
              {source?.api_key_set ? (
                <p className="text-muted-foreground text-xs">
                  {t("web.admin.issues.trackers.editor.apiKeyKeep")}
                </p>
              ) : null}
              <FieldError>{fieldErrors.api_key}</FieldError>
            </div>
          </>
        ) : null}

        {kind?.matches_reporters_by_email ? (
          <div className="flex items-start justify-between gap-4">
            <div className="space-y-1">
              <Label htmlFor={matchId}>{t("web.admin.issues.trackers.editor.matchByEmail")}</Label>
              <p className="text-muted-foreground text-xs">
                {t("web.admin.issues.trackers.editor.matchByEmailDescription")}
              </p>
            </div>
            <Switch id={matchId} checked={matchByEmail} onCheckedChange={setMatchByEmail} />
          </div>
        ) : null}

        {kind?.relays_messages ? (
          <>
            <div className="flex items-start justify-between gap-4">
              <div className="space-y-1">
                <Label htmlFor={relayId}>
                  {t("web.admin.issues.trackers.editor.relayComments")}
                </Label>
                <p className="text-muted-foreground text-xs">
                  {t("web.admin.issues.trackers.editor.relayCommentsDescription")}
                </p>
                <FieldError>{fieldErrors.relay_comments}</FieldError>
              </div>
              <Switch id={relayId} checked={relayComments} onCheckedChange={setRelayComments} />
            </div>
            <div className="flex items-start justify-between gap-4">
              <div className="space-y-1">
                <Label htmlFor={showId}>
                  {t("web.admin.issues.trackers.editor.showTrackerMessages")}
                </Label>
                <p className="text-muted-foreground text-xs">
                  {t("web.admin.issues.trackers.editor.showTrackerMessagesDescription")}
                </p>
                <FieldError>{fieldErrors.show_tracker_messages}</FieldError>
              </div>
              <Switch
                id={showId}
                checked={showTrackerMessages}
                onCheckedChange={setShowTrackerMessages}
              />
            </div>
          </>
        ) : null}

        {kind && kind.categories.length > 0 ? (
          <p className="text-muted-foreground text-xs">
            {t("web.admin.issues.trackers.editor.categoriesNote", {
              categories: joinList(kind.categories.map((category) => issueCategoryLabel(category))),
            })}
          </p>
        ) : null}

        <div className="flex items-start justify-between gap-4">
          <div className="space-y-1">
            <Label htmlFor={enabledId}>{t("web.admin.issues.trackers.editor.enabled")}</Label>
            <p className="text-muted-foreground text-xs">
              {t("web.admin.issues.trackers.editor.enabledDescription")}
            </p>
          </div>
          <Switch id={enabledId} checked={enabled} onCheckedChange={setEnabled} />
        </div>

        {descriptor ? (
          <>
            <SchemaForm
              descriptor={descriptor}
              values={config}
              onChange={(next) => {
                // Entering a value for a secret being cleared replaces it instead.
                setClearing(
                  new Set(
                    [...clearing].filter((key) => typeof next[key] !== "string" || !next[key]),
                  ),
                );
                setConfig(next);
                setConfigEdited(true);
              }}
              errors={configErrors}
              onValidityChange={setSchemaValid}
              idPrefix={`tracker-${source?.id ?? "new"}`}
              expandSections
            />
            <SavedSecretsList
              fields={descriptor.fields}
              savedSecrets={savedSecrets}
              clearing={clearing}
              onToggle={(key) => {
                const next = new Set(clearing);
                if (next.has(key)) next.delete(key);
                else next.add(key);
                setClearing(next);
              }}
            />
          </>
        ) : null}
      </div>

      {conflict ? (
        <EditorConflict
          onReload={async () => {
            // Closing drops the edits; reopening reads the newer connection.
            onDone();
          }}
        />
      ) : null}
      {formError ? (
        <p role="alert" className="text-destructive text-sm">
          {formError}
        </p>
      ) : null}

      <DialogFooter>
        <Button type="button" variant="ghost" onClick={onDone}>
          {t("common.cancel")}
        </Button>
        <Button type="submit" disabled={!canSave}>
          {save.isPending
            ? t("web.admin.issues.trackers.editor.saving")
            : t("web.admin.issues.trackers.editor.save")}
        </Button>
      </DialogFooter>
    </form>
  );
}
