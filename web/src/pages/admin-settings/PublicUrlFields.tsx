import type { ComponentProps } from "react";

import { useDebounce } from "@/hooks/useDebounce";
import { usePublicUrlStatus } from "@/hooks/queries/admin/publicUrl";
import type { useSettingsForm } from "@/hooks/useSettingsForm";
import { useT } from "@/i18n";

import { CONFIRMED_KEY, publicUrlWarning, URL_KEY } from "./publicUrl";
import { SettingField, SettingFieldStatus } from "./SettingField";

/** The form the server stores an address in. */
const canonical = (address: string) => address.trim().replace(/\/+$/, "");

/**
 * The public URL with a warning when some people can't open the address, and,
 * for a home network or VPN address, the switch that lets links use it.
 */
export function PublicUrlFields({
  form,
  ...field
}: {
  form: ReturnType<typeof useSettingsForm>;
} & Pick<ComponentProps<typeof SettingField>, "label" | "description" | "restartRequired">) {
  const t = useT();
  const address = canonical(form.getValue(URL_KEY));
  const debounced = useDebounce(address, 400);
  const { data } = usePublicUrlStatus(debounced, {
    saved: debounced === canonical(form.getPersistedValue(URL_KEY)),
  });
  const status = address !== "" && data?.address === address ? data : undefined;

  // The confirmation names the address, so editing the address ends it.
  const confirmed = address !== "" && canonical(form.getValue(CONFIRMED_KEY)) === address;
  const isPrivate = status?.reach === "private";
  // A half-typed address isn't one yet, and the server refuses to save one
  // that can't work, so only a saved one is called unusable.
  const warning =
    status && !(status.reach === "unusable" && form.isDirty(URL_KEY))
      ? publicUrlWarning({
          ...status,
          confirmed,
          // Links that work only through the saved confirmation stop without it.
          links_available: status.links_available && !status.confirmed,
        })
      : undefined;

  return (
    <>
      <SettingField
        {...field}
        dirty={form.isDirty(URL_KEY)}
        // eslint-disable-next-line formatjs/no-literal-string-in-jsx -- an example value, not text
        hint="https://silo.example.com"
        dir="ltr"
        value={form.getValue(URL_KEY)}
        onChange={(v) => {
          form.setValue(URL_KEY, v);
          // An unsaved answer was about the address before this edit.
          if (canonical(v) !== address) form.resetValue(CONFIRMED_KEY);
        }}
        managedByEnv={form.envVar(URL_KEY)}
        status={
          warning ? <SettingFieldStatus tone="warn">{t(warning)}</SettingFieldStatus> : undefined
        }
      />
      {isPrivate ? (
        <SettingField
          label={t("web.admin.settings.publicUrl.confirm.label")}
          description={t("web.admin.settings.publicUrl.confirm.description")}
          type="toggle"
          dirty={form.isDirty(CONFIRMED_KEY)}
          value={confirmed ? "true" : "false"}
          onChange={(v) => form.setValue(CONFIRMED_KEY, v === "true" ? address : "")}
        />
      ) : null}
    </>
  );
}
