import { useEffect, useMemo, useRef } from "react";

import { AdvancedSection } from "@/components/settings/AdvancedSection";
import { readPublicUrlStatus } from "@/hooks/queries/admin/publicUrl";
import { useSettingsForm } from "@/hooks/useSettingsForm";
import { useT } from "@/i18n";
import { PUBLIC_URL_KEYS } from "@/pages/admin-settings/publicUrl";
import { PublicUrlFields } from "@/pages/admin-settings/PublicUrlFields";
import { SettingField } from "@/pages/admin-settings/SettingField";

import { StepFrame, StepSection, StepSkeleton } from "../StepFrame";
import { useStepSubmit, useStepSummary } from "../useStep";

const KEYS = ["branding.server_name", ...PUBLIC_URL_KEYS, "clientip.trusted_proxies"];

/** The address the browser opened the wizard on. */
function currentOrigin(): string {
  if (typeof window === "undefined") return "";
  return window.location.origin;
}

export function ServerStep() {
  const t = useT();
  const form = useSettingsForm({ keys: useMemo(() => KEYS, []) });
  const { handleSubmit, busy, skip } = useStepSubmit(
    "server",
    form,
    t("web.setup.server.saveFailed"),
  );
  const prefilled = useRef(false);

  const serverName = form.getValue("branding.server_name");

  // Offer the address the admin is on as the public URL, but only when anyone
  // could open it: setup often runs on a home network address or localhost. It
  // is staged, not saved, and an address typed meanwhile is kept.
  const { loaded, getPersistedValue, getValue, setValue } = form;
  const current = useRef(getValue);
  useEffect(() => {
    current.current = getValue;
  }, [getValue]);
  useEffect(() => {
    if (prefilled.current || !loaded) return;
    prefilled.current = true;
    const origin = currentOrigin();
    if (getPersistedValue("server.public_url") !== "" || origin === "") return;
    void readPublicUrlStatus(origin).then(
      ({ reach }) => {
        if (reach === "public" && current.current("server.public_url") === "") {
          setValue("server.public_url", origin);
        }
      },
      () => undefined, // The field stays blank to fill in by hand.
    );
  }, [loaded, getPersistedValue, setValue]);

  useStepSummary("server", serverName.trim() || undefined);

  if (form.isPending) return <StepSkeleton rows={3} />;

  return (
    <StepFrame
      title={t("web.setup.server.title")}
      lede={t("web.setup.server.lede")}
      onSubmit={handleSubmit}
      busy={busy}
      onSkip={skip}
      footnote={t("web.setup.server.footnote")}
    >
      <StepSection>
        <SettingField
          label={t("web.setup.server.nameLabel")}
          description={t("web.setup.server.nameDescription")}
          // eslint-disable-next-line formatjs/no-literal-string-in-jsx -- an example value, not text
          hint="Silo"
          value={serverName}
          onChange={(v) => form.setValue("branding.server_name", v)}
          managedByEnv={form.envVar("branding.server_name")}
        />
        <PublicUrlFields
          form={form}
          label={t("web.setup.server.publicUrlLabel")}
          description={t("web.setup.server.publicUrlDescription")}
        />
        <AdvancedSection
          id="setup.server"
          title={t("web.setup.server.proxyTitle")}
          count={1}
          forceOpen={form.isDirty("clientip.trusted_proxies")}
        >
          <SettingField
            label={t("web.setup.server.trustedProxiesLabel")}
            description={t("web.setup.server.trustedProxiesDescription")}
            // eslint-disable-next-line formatjs/no-literal-string-in-jsx -- an example value, not text
            hint="172.16.0.0/12, 203.0.113.7/32"
            dir="ltr"
            value={form.getValue("clientip.trusted_proxies")}
            onChange={(v) => form.setValue("clientip.trusted_proxies", v)}
            managedByEnv={form.envVar("clientip.trusted_proxies")}
          />
        </AdvancedSection>
      </StepSection>
    </StepFrame>
  );
}
