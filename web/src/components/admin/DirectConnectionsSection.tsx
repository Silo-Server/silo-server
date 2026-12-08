import { Loader2 } from "lucide-react";

import { SaveBar } from "@/components/SaveBar";
import { AdvancedSection } from "@/components/settings/AdvancedSection";
import { Button } from "@/components/ui/button";
import {
  useAdminDirectConnectionsStatus,
  useRefreshDirectConnections,
  type DirectConnectionsHostStatus,
} from "@/hooks/queries/admin/directConnections";
import { useSettingsForm } from "@/hooks/useSettingsForm";
import { useT } from "@/i18n";
import { formatDateTime } from "@/lib/datetime";
import { AddressListField } from "@/pages/admin-settings/AddressListField";
import { FieldGroup } from "@/pages/admin-settings/FieldGroup";
import { SettingField } from "@/pages/admin-settings/SettingField";

import { ConnectedDevices } from "./direct-connections/ConnectedDevices";
import { DirectConnectionsSummary } from "./direct-connections/DirectConnectionsSummary";
import { EndpointCandidateGroups } from "./direct-connections/EndpointCandidateGroups";
import { FeatureGroup, TuningAndListeners } from "./direct-connections/HostDiagnostics";

const ENABLED = "direct_connections.enabled";
const PORT_MAPPING = "direct_connections.port_mapping";
const STUN_SERVERS = "direct_connections.stun_servers";
const ANNOUNCED_ENDPOINTS = "direct_connections.announced_endpoints";
const ADVANCED_KEYS = [PORT_MAPPING, STUN_SERVERS, ANNOUNCED_ENDPOINTS];
const KEYS = [ENABLED, ...ADVANCED_KEYS];

/** Decorative separator between the host's name and its last check; not text, so not translated. */
const SEPARATOR = " · ";

/** Not translated: sample entries for an empty list input. */
const STUN_PLACEHOLDER = "stun.example.com:3478";
const ANNOUNCED_PLACEHOLDER = "home.example.net:51820";

/** The sentence that says what Run check does, the button, and when the host last checked. */
function RunCheck({
  host,
  error,
}: {
  host: DirectConnectionsHostStatus | undefined;
  error: Error | null;
}) {
  const t = useT();
  const refresh = useRefreshDirectConnections();

  return (
    <div className="space-y-3 py-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <p className="text-muted-foreground text-sm">
          {t("web.admin.settings.network.direct.readinessNote")}
        </p>
        <Button
          type="button"
          variant="outline"
          size="sm"
          disabled={refresh.isPending}
          onClick={() => refresh.mutate()}
        >
          {refresh.isPending ? (
            <Loader2 className="size-4 animate-spin" aria-hidden="true" />
          ) : null}
          {t("web.admin.settings.network.direct.runCheck")}
        </Button>
      </div>
      {refresh.isError ? (
        <p className="text-destructive text-sm" role="alert">
          {refresh.error.message}
        </p>
      ) : null}
      {error ? (
        <p className="text-destructive text-sm" role="alert">
          {error.message}
        </p>
      ) : null}
      {host ? (
        <p className="text-muted-foreground text-xs">
          {[
            t("web.admin.settings.network.host.apiServer"),
            t("web.admin.settings.network.direct.lastChecked", {
              time: formatDateTime(host.checked_at, { seconds: false }),
            }),
          ].join(SEPARATOR)}
        </p>
      ) : null}
    </div>
  );
}

/**
 * The direct-connections toggle and its summary; once the setting is on, the readiness check,
 * the addresses offered to devices, the diagnostics and the connected devices; and Advanced.
 */
export function DirectConnectionsSection() {
  const t = useT();
  const form = useSettingsForm({ keys: KEYS });
  const status = useAdminDirectConnectionsStatus();
  // Readiness and connected devices follow the saved value. A staged Advanced edit keeps
  // Advanced and the SaveBar reachable after the feature turns off, so an administrator can
  // still save or discard it.
  const enabled = form.getPersistedValue(ENABLED) === "true";
  const advancedDirty = ADVANCED_KEYS.some((key) => form.isDirty(key));
  // A failed poll keeps the last good result in the query. It is not current, so it counts as no
  // host: the tiles and the address list say "Not available" and the diagnostics are hidden, beside
  // the error.
  const host = status.error ? undefined : status.data?.hosts[0];

  return (
    <>
      <FieldGroup
        label={t("web.admin.settings.network.direct.title")}
        description={t("web.admin.settings.network.direct.udpDescription", {
          variable: "SILO_NET_DIRECT_UDP_PORT",
        })}
        dirty={form.dirtyCount > 0}
      >
        {form.loadError && !form.loaded ? (
          <div role="alert" className="flex items-center justify-between gap-3 text-sm">
            <p>{t("web.admin.settings.network.direct.loadError")}</p>
            <Button variant="outline" size="sm" onClick={() => void form.retryLoad()}>
              {t("common.retry")}
            </Button>
          </div>
        ) : null}
        {/* Until the settings load the toggle shows no saved value, so it cannot be edited. */}
        <SettingField
          label={t("web.admin.settings.network.direct.enable")}
          type="toggle"
          value={form.getValue(ENABLED)}
          onChange={(value) => form.setValue(ENABLED, value)}
          dirty={form.isDirty(ENABLED)}
          disabled={form.isSaving || !form.loaded}
        />
        <DirectConnectionsSummary
          enabled={enabled}
          loading={status.isLoading}
          error={status.error}
          host={host}
        />
        {enabled ? (
          <>
            <RunCheck host={host} error={status.error} />
            <EndpointCandidateGroups loading={status.isLoading} host={host} />
            {host ? (
              <>
                <FeatureGroup
                  kind="network"
                  title={t("web.admin.settings.network.direct.group.network")}
                  host={host}
                />
                <FeatureGroup
                  kind="local"
                  title={t("web.admin.settings.network.direct.group.thisServer")}
                  host={host}
                />
                <TuningAndListeners host={host} />
              </>
            ) : null}
            <ConnectedDevices />
          </>
        ) : null}
        {form.loaded ? (
          <AdvancedSection
            id="network-access.direct-connections"
            count={ADVANCED_KEYS.length}
            forceOpen={advancedDirty}
          >
            <SettingField
              label={t("web.admin.settings.network.direct.portMapping.label")}
              type="toggle"
              description={t("web.admin.settings.network.direct.portMapping.description")}
              value={form.getValue(PORT_MAPPING)}
              onChange={(value) => form.setValue(PORT_MAPPING, value)}
              dirty={form.isDirty(PORT_MAPPING)}
              disabled={form.isSaving}
            />
            <AddressListField
              label={t("web.admin.settings.network.direct.stunServers.label")}
              description={t("web.admin.settings.network.direct.stunServers.description")}
              addLabel={t("web.admin.settings.network.direct.stunServers.add")}
              placeholder={STUN_PLACEHOLDER}
              value={form.getValue(STUN_SERVERS)}
              onChange={(value) => form.setValue(STUN_SERVERS, value)}
              dirty={form.isDirty(STUN_SERVERS)}
              disabled={form.isSaving}
            />
            <AddressListField
              label={t("web.admin.settings.network.direct.announcedEndpoints.label")}
              description={t("web.admin.settings.network.direct.announcedEndpoints.description")}
              addLabel={t("web.admin.settings.network.direct.announcedEndpoints.add")}
              placeholder={ANNOUNCED_PLACEHOLDER}
              value={form.getValue(ANNOUNCED_ENDPOINTS)}
              onChange={(value) => form.setValue(ANNOUNCED_ENDPOINTS, value)}
              dirty={form.isDirty(ANNOUNCED_ENDPOINTS)}
              disabled={form.isSaving}
            />
          </AdvancedSection>
        ) : null}
      </FieldGroup>
      <SaveBar
        dirtyCount={form.dirtyCount}
        onSave={form.save}
        onDiscard={form.discard}
        isSaving={form.isSaving}
      />
    </>
  );
}
