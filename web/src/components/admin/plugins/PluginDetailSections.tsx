import { useId, useState, type ReactNode } from "react";
import { ExternalLink, ShieldAlert } from "lucide-react";

import type {
  PluginCatalogEntry,
  PluginConfigSchema,
  PluginInstallation,
  PluginPresentation,
  PluginSignature,
} from "@/api/types";
import { TurnOffSignInDialog } from "@/components/admin/plugins/TurnOffSignInDialog";
import { useGroupRulesOffer } from "@/components/admin/plugins/useSignInProviderChange";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import { Badge } from "@/components/ui/badge";
import { Switch } from "@/components/ui/switch";
import {
  useSavePluginAuthBinding,
  useSavePluginConfig,
  useSavePluginTaskBinding,
  useTestPluginConfig,
} from "@/hooks/queries/admin/plugins";
import { useT, type MessageKey } from "@/i18n";
import { formatDate, formatDateTime } from "@/lib/datetime";
import {
  configPanelId,
  installationTier,
  licenseLabel,
  pluginResourceLinks,
  safeExternalURL,
  signatureRepositoryLabel,
  sourceLabel,
} from "@/lib/pluginPresentation";
import { describeTrigger, pluginTaskPath, pluginTaskTrigger } from "@/lib/taskTrigger";

import { humanizeConfigKey } from "./configSchemaAdminForm";
import { PluginConfigForm } from "./PluginConfigForm";
import { PluginMarkdown } from "./PluginMarkdown";
import { ownValue } from "./schemaFormUtils";

export function DetailPanel({
  id,
  title,
  description,
  badge,
  children,
}: {
  id?: string;
  title: string;
  description?: ReactNode;
  badge?: ReactNode;
  children?: ReactNode;
}) {
  return (
    <section id={id} className="bg-card scroll-mt-24 rounded-2xl border px-5 py-5 lg:scroll-mt-4">
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="text-base font-semibold tracking-tight">{title}</h2>
        {badge}
      </div>
      {description ? (
        <div className="text-muted-foreground mt-1 max-w-prose text-[0.84375rem]">
          {description}
        </div>
      ) : null}
      {children ? <div className="mt-4">{children}</div> : null}
    </section>
  );
}

function configTitle(schema: PluginConfigSchema): string {
  return schema.title?.trim() || humanizeConfigKey(schema.key);
}

/** Every settings panel an installed plugin declares, or a note when it has none. */
export function PluginSettingsPanels({
  installation,
  missingKeys,
}: {
  installation: PluginInstallation;
  missingKeys: Set<string>;
}) {
  const t = useT();
  const bindingNotePrefix = useId();
  const saveConfig = useSavePluginConfig();
  const testConfig = useTestPluginConfig();
  const saveAuthBinding = useSavePluginAuthBinding();
  const saveTaskBinding = useSavePluginTaskBinding();
  const rulesOffer = useGroupRulesOffer(installation);
  const [turningOff, setTurningOff] = useState<string | null>(null);
  const capabilities = installation.capabilities ?? [];
  const globalConfigs = installation.global_configs ?? [];
  const globalConfigSchema = installation.global_config_schema ?? [];
  const authBindings = installation.auth_bindings ?? [];
  const taskBindings = installation.task_bindings ?? [];
  const authCapabilities = capabilities.filter((c) => c.type === "auth_provider.v1");
  const taskCapabilities = capabilities.filter((c) => c.type === "scheduled_task.v1");

  function saveSignIn(capabilityId: string, enabled: boolean) {
    const index = authCapabilities.findIndex((capability) => capability.id === capabilityId);
    const binding = authBindings.find((entry) => entry.capability_id === capabilityId);
    saveAuthBinding.mutate(
      {
        id: installation.id,
        body: {
          capability_id: capabilityId,
          enabled,
          display_order: binding?.display_order ?? index + 1,
          auto_provision: binding?.auto_provision ?? true,
          default_login: binding?.default_login ?? false,
        },
      },
      { onSuccess: () => (enabled ? void rulesOffer.check() : undefined) },
    );
  }

  if (
    globalConfigSchema.length === 0 &&
    authCapabilities.length === 0 &&
    taskCapabilities.length === 0
  ) {
    return (
      <DetailPanel
        title={t("web.admin.plugins.settings.title")}
        description={t("web.admin.plugins.settings.noneInstalled")}
      />
    );
  }

  return (
    <>
      {globalConfigSchema.map((schema) => {
        const saved = globalConfigs.find((entry) => entry.key === schema.key);
        return (
          <DetailPanel
            key={schema.key}
            id={configPanelId(schema.key)}
            title={configTitle(schema)}
            description={schema.description}
            badge={
              missingKeys.has(schema.key) ? (
                <Badge
                  variant="outline"
                  className="border-warning/40 text-warning text-[0.6875rem]"
                >
                  {t("web.admin.plugins.settings.required")}
                </Badge>
              ) : null
            }
          >
            <PluginConfigForm
              bare
              schema={schema}
              value={saved?.value}
              configuredSecrets={saved?.configured_secrets}
              managedFields={ownValue(installation.env_managed?.config_fields, schema.key)}
              isSaving={saveConfig.isPending}
              isTesting={testConfig.isPending}
              onTest={
                installation.connection_check_supported
                  ? (key, nextValue, clearSecrets) =>
                      testConfig.mutateAsync({
                        id: installation.id,
                        body: { key, value: nextValue, clear_secrets: clearSecrets },
                      })
                  : undefined
              }
              onSave={(key, nextValue, clearSecrets) =>
                saveConfig.mutate({
                  id: installation.id,
                  body: { key, value: nextValue, clear_secrets: clearSecrets },
                })
              }
            />
          </DetailPanel>
        );
      })}

      {authCapabilities.length > 0 ? (
        <DetailPanel
          title={t("web.admin.plugins.settings.signInTitle")}
          description={t("web.admin.plugins.settings.signInDescription")}
        >
          <ul className="divide-y rounded-xl border">
            {authCapabilities.map((capability, index) => {
              const binding = authBindings.find((e) => e.capability_id === capability.id);
              const label = capability.display_name || capability.id;
              const locked = capability.env_managed?.includes("enabled") === true;
              const noteId = `${bindingNotePrefix}-${index}`;
              return (
                <li key={capability.id} className="flex items-center justify-between gap-4 p-3.5">
                  <div className="min-w-0">
                    <p className="text-sm font-medium">{label}</p>
                    {capability.description ? (
                      <p className="text-muted-foreground text-[0.8125rem]">
                        {capability.description}
                      </p>
                    ) : null}
                    {binding?.callback_pending ? (
                      <p className="text-muted-foreground text-xs">
                        {t("web.admin.plugins.provisioning.pending")}
                      </p>
                    ) : null}
                    {locked ? (
                      <p id={noteId} className="text-muted-foreground text-xs">
                        {t("web.admin.plugins.provisioning.managed")}
                      </p>
                    ) : null}
                  </div>
                  <Switch
                    aria-label={t("web.admin.plugins.settings.offerSignIn", { label })}
                    aria-describedby={locked ? noteId : undefined}
                    checked={binding?.enabled ?? false}
                    disabled={saveAuthBinding.isPending || locked}
                    onCheckedChange={(checked) =>
                      checked ? saveSignIn(capability.id, true) : setTurningOff(capability.id)
                    }
                  />
                </li>
              );
            })}
          </ul>
          <TurnOffSignInDialog
            installation={installation}
            open={turningOff !== null}
            onOpenChange={(open) => (!open ? setTurningOff(null) : undefined)}
            isPending={saveAuthBinding.isPending}
            onConfirm={() => (turningOff !== null ? saveSignIn(turningOff, false) : undefined)}
          />
          {rulesOffer.dialog}
        </DetailPanel>
      ) : null}

      {taskCapabilities.length > 0 ? (
        <DetailPanel
          title={t("web.admin.plugins.settings.tasksTitle")}
          description={t("web.admin.plugins.settings.tasksDescription")}
        >
          <ul className="divide-y rounded-xl border">
            {taskCapabilities.map((capability) => {
              const binding = taskBindings.find((e) => e.capability_id === capability.id);
              const label = capability.display_name || capability.id;
              const trigger = pluginTaskTrigger(binding?.trigger, capability.default_schedule);
              const registered = installation.enabled && (binding?.enabled ?? true);
              return (
                <li key={capability.id} className="flex items-center justify-between gap-4 p-3.5">
                  <div className="min-w-0 space-y-0.5">
                    <p className="text-sm font-medium">{label}</p>
                    {capability.description ? (
                      <p className="text-muted-foreground text-[0.8125rem]">
                        {capability.description}
                      </p>
                    ) : null}
                    <p className="text-muted-foreground text-[0.8125rem]">
                      {t("web.admin.plugins.settings.defaultSchedule", {
                        schedule: describeTrigger(trigger),
                      })}
                    </p>
                    {registered ? (
                      <ViewTransitionLink
                        to={pluginTaskPath(installation.id, capability.id)}
                        className="text-foreground/85 hover:text-foreground text-[0.8125rem] underline underline-offset-4"
                      >
                        {t("web.admin.plugins.settings.scheduleLink")}
                      </ViewTransitionLink>
                    ) : null}
                  </div>
                  <Switch
                    aria-label={t("web.admin.plugins.settings.runTask", { label })}
                    checked={binding?.enabled ?? true}
                    disabled={saveTaskBinding.isPending}
                    onCheckedChange={(checked) =>
                      saveTaskBinding.mutate({
                        id: installation.id,
                        capabilityId: capability.id,
                        // Resend a trigger set through the API; with none,
                        // the task follows its manifest default.
                        body: { enabled: checked, trigger: binding?.trigger ?? {} },
                      })
                    }
                  />
                </li>
              );
            })}
          </ul>
        </DetailPanel>
      ) : null}
    </>
  );
}

/** Read-only list of the settings an uninstalled plugin will ask for. */
export function PluginDeclaredSettings({ schemas }: { schemas: PluginConfigSchema[] }) {
  const t = useT();
  if (schemas.length === 0) {
    return (
      <DetailPanel
        title={t("web.admin.plugins.settings.title")}
        description={t("web.admin.plugins.settings.nonePreview")}
      />
    );
  }
  return (
    <DetailPanel
      title={t("web.admin.plugins.settings.title")}
      description={t("web.admin.plugins.settings.previewDescription")}
    >
      <ul className="divide-y">
        {schemas.map((schema) => (
          <li key={schema.key} className="space-y-0.5 py-2.5 first:pt-0 last:pb-0">
            <p className="flex items-center gap-2 text-sm font-medium">
              {configTitle(schema)}
              {schema.required ? (
                <Badge variant="outline" className="text-[0.6875rem]">
                  {t("web.admin.plugins.settings.required")}
                </Badge>
              ) : null}
            </p>
            {schema.description ? (
              <p className="text-muted-foreground text-[0.8125rem]">{schema.description}</p>
            ) : null}
          </li>
        ))}
      </ul>
    </DetailPanel>
  );
}

function RailPanel({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section className="bg-card rounded-2xl border px-4 py-4">
      <h2 className="mb-2.5 text-sm font-semibold">{title}</h2>
      {children}
    </section>
  );
}

function Fact({ label, children }: { label: string; children: ReactNode }) {
  return (
    <>
      <dt className="text-muted-foreground">{label}</dt>
      <dd className="min-w-0 [overflow-wrap:anywhere]">{children}</dd>
    </>
  );
}

/** The Release signature row's value: what the check proved, or why there is nothing to show. */
function SignatureFact({ signature }: { signature: PluginSignature }) {
  const t = useT();
  switch (signature.state) {
    case "verified": {
      const sourceRepo = signature.source_repo;
      const verifiedAt = signature.verified_at
        ? t("web.admin.plugins.signature.verifiedAt", {
            date: formatDateTime(signature.verified_at),
          })
        : undefined;
      // The server names the repository for every verified row; without one,
      // say only that it verified rather than show it as unchecked.
      if (!sourceRepo) {
        return <>{verifiedAt ?? t("web.admin.plugins.signature.verifiedNoRepository")}</>;
      }
      const href = safeExternalURL(sourceRepo);
      return (
        <>
          <span className="block">
            {t("web.admin.plugins.signature.verified", {
              repository: signatureRepositoryLabel(sourceRepo),
              link: (chunks: ReactNode[]) =>
                href ? (
                  <a
                    href={href}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="underline underline-offset-4"
                  >
                    {chunks}
                  </a>
                ) : (
                  <>{chunks}</>
                ),
            })}
          </span>
          {verifiedAt ? (
            <span className="text-muted-foreground block text-[0.78125rem]">{verifiedAt}</span>
          ) : null}
        </>
      );
    }
    case "invalid":
      return (
        <span className="text-warning inline-flex items-center gap-1">
          <ShieldAlert aria-hidden="true" className="size-3.5 shrink-0" />
          {t("web.admin.plugins.signature.invalid")}
        </span>
      );
    case "unsigned":
      return <>{t("web.admin.plugins.signature.unsigned")}</>;
    default:
      return <>{t("web.admin.plugins.signature.unknown")}</>;
  }
}

const RUNTIME_STATE_LABELS: Record<string, MessageKey> = {
  stopped: "web.admin.plugins.rail.stateStopped",
  starting: "web.admin.plugins.rail.stateStarting",
  running: "web.admin.plugins.rail.stateRunning",
  backoff: "web.admin.plugins.rail.stateBackoff",
  failed: "web.admin.plugins.rail.stateFailed",
};

// Silo manages one repository per these tiers, named like the tier itself, so
// the Source row already names it.
const MANAGED_TIERS = new Set<string>(["silo", "approved_community"]);

/** The plugin page's side column: setup notes, description, process status, and details. */
export function PluginDetailRail({
  pluginID,
  presentation,
  installation,
  catalogEntry,
}: {
  pluginID: string;
  presentation?: PluginPresentation;
  installation?: PluginInstallation;
  catalogEntry?: PluginCatalogEntry;
}) {
  const t = useT();
  const tier = installation
    ? installationTier(installation)
    : (catalogEntry?.source_kind ?? "external");
  // An installation only borrows details from a catalog entry with the same
  // plugin ID when it came from a catalog; an Unverified one has its own.
  const catalogFallback = tier === "unverified" ? undefined : catalogEntry;
  const repositoryName = installation?.repository_name || catalogFallback?.repository_name;
  const repoURL = installation?.repo_url || catalogFallback?.repo_url;
  const links = pluginResourceLinks(presentation, repoURL);
  const publisher = presentation?.publisher_name?.trim();
  const publisherURL = safeExternalURL(presentation?.publisher_url);
  const runtime = installation?.runtime;
  const stateLabel = runtime ? RUNTIME_STATE_LABELS[runtime.state] : undefined;

  return (
    <aside className="flex flex-col gap-3.5" aria-label={t("web.admin.plugins.rail.label")}>
      {presentation?.setup_markdown?.trim() ? (
        <RailPanel title={t("web.admin.plugins.rail.setup")}>
          <PluginMarkdown source={presentation.setup_markdown} className="text-foreground/85" />
        </RailPanel>
      ) : null}
      {presentation?.description_markdown?.trim() ? (
        <RailPanel title={t("web.admin.plugins.rail.about")}>
          <PluginMarkdown
            source={presentation.description_markdown}
            className="text-foreground/85"
          />
        </RailPanel>
      ) : null}
      {runtime?.resident ? (
        <RailPanel title={t("web.admin.plugins.rail.process")}>
          <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-2 text-[0.84375rem]">
            <Fact label={t("web.admin.plugins.rail.state")}>
              {stateLabel ? t(stateLabel) : runtime.state}
            </Fact>
            <Fact label={t("web.admin.plugins.rail.restarts")}>{runtime.restart_count}</Fact>
            {runtime.last_started_at ? (
              <Fact label={t("web.admin.plugins.rail.lastStarted")}>
                {formatDateTime(runtime.last_started_at)}
              </Fact>
            ) : null}
            {runtime.next_restart_at ? (
              <Fact label={t("web.admin.plugins.rail.nextRestart")}>
                {formatDateTime(runtime.next_restart_at)}
              </Fact>
            ) : null}
          </dl>
        </RailPanel>
      ) : null}
      <RailPanel title={t("web.admin.plugins.rail.details")}>
        <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-2 text-[0.84375rem]">
          <Fact label={t("web.admin.plugins.rail.pluginId")}>
            <span className="font-mono text-[0.78125rem]">{pluginID}</span>
          </Fact>
          {publisher ? (
            <Fact label={t("web.admin.plugins.rail.publisher")}>
              {publisherURL ? (
                <a
                  href={publisherURL}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="underline underline-offset-4"
                >
                  {publisher}
                </a>
              ) : (
                publisher
              )}
            </Fact>
          ) : null}
          <Fact label={t("web.admin.plugins.rail.source")}>{sourceLabel(tier)}</Fact>
          {repositoryName && !MANAGED_TIERS.has(tier) ? (
            <Fact label={t("web.admin.plugins.rail.repository")}>{repositoryName}</Fact>
          ) : null}
          <Fact label={t("web.admin.plugins.rail.license")}>
            {licenseLabel(presentation?.license_spdx)}
          </Fact>
          {installation ? (
            <Fact label={t("web.admin.plugins.signature.label")}>
              <SignatureFact signature={installation.signature} />
            </Fact>
          ) : null}
          {installation?.created_at ? (
            <Fact label={t("web.admin.plugins.rail.installed")}>
              {formatDate(installation.created_at, "medium")}
            </Fact>
          ) : null}
        </dl>
        {links.length > 0 ? (
          <div className="mt-3.5 flex flex-wrap gap-x-4 gap-y-1.5 text-[0.84375rem]">
            {/* Fixed order (source, changelog, support), so the index is a stable key. */}
            {links.map((link, index) => (
              <a
                key={index}
                href={link.url}
                target="_blank"
                rel="noopener noreferrer"
                className="text-foreground/85 hover:text-foreground inline-flex items-center gap-1"
              >
                {link.label}
                <ExternalLink aria-hidden="true" className="text-muted-foreground size-3" />
              </a>
            ))}
          </div>
        ) : null}
      </RailPanel>
    </aside>
  );
}
