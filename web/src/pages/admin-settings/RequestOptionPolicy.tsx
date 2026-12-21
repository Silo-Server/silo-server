import { requestFieldLabel } from "@/lib/requestOptions";
import type { RequestIntegration, RequestIntegrationOptions } from "@/api/types";
import type { RequestIntegrationDescription } from "@/api/v2/adminRequests";
import { ownValue } from "@/components/admin/plugins/schemaFormUtils";
import { useT } from "@/i18n";
import { isLegacyProfileKey } from "@/lib/adminRequestRouterLegacy";
import { SettingField } from "./SettingField";

interface Props {
  description: RequestIntegrationDescription;
  config: Record<string, unknown>;
  options: RequestIntegrationOptions;
  policy: RequestIntegration["request_options"];
  profilesRestricted: boolean;
  legacyProfileKeys: boolean;
  onChange: (policy: Record<string, string>) => void;
}

export function RequestOptionPolicy({
  description,
  config,
  options,
  policy,
  profilesRestricted,
  legacyProfileKeys,
  onChange,
}: Props) {
  const t = useT();
  const request = description.requester_fields ?? [];
  const approve = description.approver_fields ?? [];
  const fields = new Map([...request, ...approve].map((field) => [field.key, field]));
  if (!fields.size) return null;
  const roles = {
    locked: t("web.admin.requests.options.locked"),
    requester: t("web.requests.options.requester"),
    approver: t("web.requests.options.approver"),
    both: t("web.admin.requests.options.both"),
  };
  return (
    <section className="border-border space-y-1 border-t pt-4">
      <h3 className="text-sm font-semibold">{t("web.admin.requests.options.title")}</h3>
      <p className="text-muted-foreground text-sm">{t("web.admin.requests.options.hint")}</p>
      <div>
        {Array.from(fields.values(), ({ key, label, role, options: values }) => {
          const canRequest = request.some((field) => field.key === key);
          const canApprove = approve.some((field) => field.key === key);
          const allowed = [{ value: "locked", label: roles.locked }];
          if (canRequest) allowed.push({ value: "requester", label: roles.requester });
          if (canApprove) allowed.push({ value: "approver", label: roles.approver });
          if (canRequest && canApprove) allowed.push({ value: "both", label: roles.both });
          const current = ownValue(config, key);
          const choices = ownValue(options, key) ?? values;
          const name = choices?.find((item) => item.value === String(current))?.label;
          return (
            <SettingField
              key={key}
              label={requestFieldLabel(t, label)}
              type="select"
              description={
                profilesRestricted &&
                (role === "profile" || (!role && legacyProfileKeys && isLegacyProfileKey(key)))
                  ? undefined
                  : name
                    ? t("web.admin.requests.options.default", { value: name })
                    : t("web.admin.requests.options.serverDefault")
              }
              value={ownValue(policy, key) ?? "locked"}
              options={allowed}
              onChange={(value) => {
                const next = { ...policy, [key]: value };
                if (value === "locked") delete next[key];
                onChange(next);
              }}
            />
          );
        })}
      </div>
    </section>
  );
}
