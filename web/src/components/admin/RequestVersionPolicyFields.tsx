import type { ReactNode } from "react";
import { useQueries } from "@tanstack/react-query";
import type { RequestVersionPolicy, RequestVersionRule } from "@/api/types";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useAdminPluginInstallations } from "@/hooks/queries/admin/plugins";
import {
  requestDescriptionQuery,
  useAdminRequestCapabilities,
  useRequestIntegrations,
  useRequestRouting,
} from "@/hooks/queries/admin/requests";
import { useVersionLabel } from "@/hooks/useVersionLabel";
import { useT } from "@/i18n";
import {
  requestRouterInstallations,
  resultsOnly,
  serverServesMediaType,
  supportsResultSelection,
} from "@/pages/admin-settings/requestServerModel";
import { joinList } from "@/lib/appLocale";

interface PolicyFieldsProps {
  policy: RequestVersionPolicy;
  onChange: (policy: RequestVersionPolicy) => void;
  disabled?: boolean;
  server?: boolean;
}

function PolicyRow({
  name,
  current,
  disabled,
  server,
  onChange,
}: Pick<PolicyFieldsProps, "disabled" | "server"> & {
  name: string;
  current?: RequestVersionRule;
  onChange: (rule: RequestVersionRule | undefined) => void;
}) {
  const t = useT();
  return (
    <div className="grid min-w-0 grid-cols-2 items-center gap-2 py-3 @md:grid-cols-[minmax(5rem,1fr)_1fr_1fr] @md:gap-4">
      <span className="col-span-2 text-sm font-medium wrap-anywhere @md:col-span-1">{name}</span>
      {(["allowed", "require_approval"] as const).map((field) => {
        const allow = field === "allowed";
        const label = allow
          ? t("web.requests.versions.access")
          : t("web.requests.versions.approvalMode");
        const value = current?.[field];
        function edit(next: string) {
          const entry = { ...current };
          if (next === "inherit") delete entry[field];
          else entry[field] = next === "true";
          onChange(Object.keys(entry).length ? entry : undefined);
        }
        return (
          <div className="min-w-0 space-y-1.5" key={field}>
            <span className="text-muted-foreground block text-xs">{label}</span>
            <Select
              value={value === undefined ? "inherit" : String(value)}
              onValueChange={edit}
              disabled={disabled}
            >
              <SelectTrigger
                wrapValue
                aria-label={[name, label].join(" · ")}
                className="w-full min-w-0"
              >
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="inherit">
                  {!server
                    ? t("web.requests.versions.inherit")
                    : allow
                      ? t("web.requests.versions.off")
                      : t("web.requests.versions.usual")}
                </SelectItem>
                <SelectItem value="true">
                  {allow ? t("web.requests.versions.allow") : t("web.requests.versions.manual")}
                </SelectItem>
                <SelectItem value="false">
                  {allow ? t("web.requests.versions.block") : t("web.requests.versions.auto")}
                </SelectItem>
              </SelectContent>
            </Select>
          </div>
        );
      })}
    </div>
  );
}

// One grant applies across a provider's connections and aliases. Show the
// server names so identical labels from different providers stay distinct.
function ProviderPolicies({
  policy,
  onChange,
  server,
  disabled,
  children,
}: PolicyFieldsProps & { children: ReactNode }) {
  const t = useT();
  const integrations = useRequestIntegrations();
  const installations = useAdminPluginInstallations();
  const routing = useRequestRouting();
  const routers = requestRouterInstallations(
    (installations.data ?? []).filter((item) => item.enabled),
  );
  const connections = integrations.data ?? [];
  const loading = integrations.isPending || installations.isPending || routing.isPending;
  const error = integrations.isError || installations.isError || routing.isError;
  const legacy =
    policy.standard || policy.uhd || (!loading && !error && !resultsOnly(connections, routers));
  const destinations = connections.flatMap((connection) => {
    if (!connection.enabled || !supportsResultSelection(connection, routers)) return [];
    return (["movie", "series"] as const)
      .filter(
        (media) =>
          (media === "movie" ? routing.data?.plan_movies : routing.data?.plan_series) &&
          serverServesMediaType(connection, media),
      )
      .map((media) => ({ connection, media }));
  });
  const probes = useQueries({
    queries: destinations.map(({ connection, media }) =>
      requestDescriptionQuery(connection, media),
    ),
  });
  const choices = new Map<string, { label: string; servers: Set<string> }>();
  const unreachable = new Set<string>();
  probes.forEach(({ data, isError }, i) => {
    const { connection, media } = destinations[i]!;
    if (isError) unreachable.add(connection.name);
    if (!data?.media_types.includes(media)) return;
    for (const { label, result_ref } of data.variants) {
      if (!result_ref || !label?.trim()) continue;
      const choice = choices.get(result_ref) ?? { label, servers: new Set<string>() };
      choice.servers.add(connection.name);
      choices.set(result_ref, choice);
    }
  });
  return (
    <>
      {legacy ? children : null}
      {!legacy &&
      !loading &&
      !error &&
      !choices.size &&
      !probes.some((p) => p.isPending) &&
      !unreachable.size ? (
        <p className="text-muted-foreground py-3 text-sm">
          {t("web.admin.settings.requests.destination.noOptions")}
        </p>
      ) : null}
      {Array.from(choices, ([ref, { label, servers }]) => (
        <PolicyRow
          key={ref}
          name={[label, joinList(Array.from(servers))].join(" · ")}
          current={policy.results?.[ref]}
          server={server}
          disabled={disabled}
          onChange={(rule) => {
            // Keep grants for offline providers. An empty map explicitly clears the last rule.
            const results = { ...policy.results };
            if (rule) results[ref] = rule;
            else delete results[ref];
            onChange({ ...policy, results });
          }}
        />
      ))}
      {loading || probes.some((probe) => probe.isPending) ? (
        <p className="text-muted-foreground py-3 text-sm" role="status">
          {t("common.loading")}
        </p>
      ) : null}
      {error ? (
        <p className="text-warning-label py-3 text-sm" role="alert">
          {t("web.admin.settings.requests.servers.loadFailed")}
        </p>
      ) : null}
      {unreachable.size ? (
        <p className="text-warning-label py-3 text-sm" role="alert">
          {[
            joinList(Array.from(unreachable)),
            t("web.admin.settings.requests.servers.unreachable"),
          ].join(" · ")}
        </p>
      ) : null}
    </>
  );
}

export function RequestVersionPolicyFields(props: PolicyFieldsProps) {
  const { policy, onChange, disabled, server } = props;
  const t = useT();
  const versionLabel = useVersionLabel();
  const capabilities = useAdminRequestCapabilities();
  const tiers = (["standard", "uhd"] as const).map((version) => (
    <PolicyRow
      key={version}
      name={versionLabel(version)}
      current={policy[version]}
      server={server}
      disabled={disabled}
      onChange={(rule) => {
        const next = { ...policy };
        if (rule) next[version] = rule;
        else delete next[version];
        onChange(next);
      }}
    />
  ));
  return (
    <div className="min-w-0 space-y-3">
      {!server && <h4 className="text-sm font-medium">{t("web.requests.versions.title")}</h4>}
      <div className="divide-border @container divide-y rounded-lg border px-3">
        {capabilities.isPending ? (
          <p className="text-muted-foreground py-3 text-sm" role="status">
            {t("common.loading")}
          </p>
        ) : capabilities.data?.integration_descriptions ? (
          <ProviderPolicies {...props}>{tiers}</ProviderPolicies>
        ) : (
          tiers
        )}
      </div>
      {!server && (
        <p className="text-muted-foreground text-xs">{t("web.requests.versions.inheritHelp")}</p>
      )}
    </div>
  );
}
