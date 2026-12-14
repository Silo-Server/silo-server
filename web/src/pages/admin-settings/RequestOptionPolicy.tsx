import type { RequestIntegration, RequestIntegrationOptions } from "@/api/types";
import type { RequestIntegrationDescription } from "@/api/v2/adminRequests";
import { ownValue } from "@/components/admin/plugins/schemaFormUtils";
import { useServerText } from "@/i18n";
import { isQualityProfileKey } from "./requestServerModel";
import { SettingField } from "./SettingField";

interface Props {
  description: RequestIntegrationDescription;
  config: Record<string, unknown>;
  options: RequestIntegrationOptions;
  policy: RequestIntegration["request_options"];
  profilesRestricted: boolean;
  onChange: (policy: Record<string, string>) => void;
}

export function RequestOptionPolicy({
  description,
  config,
  options,
  policy,
  profilesRestricted,
  onChange,
}: Props) {
  const text = useServerText();
  const request = description.requester_fields ?? [];
  const approve = description.approver_fields ?? [];
  const fields = new Map([...request, ...approve].map((field) => [field.key, field]));
  if (!fields.size) return null;
  const roles = {
    locked: text("web.admin.requests.options.locked", undefined, "Locked"),
    requester: text("web.requests.options.requester", undefined, "Requester"),
    approver: text("web.requests.options.approver", undefined, "Approver"),
    both: text("web.admin.requests.options.both", undefined, "Both"),
  };
  return (
    <section className="border-border space-y-1 border-t pt-4">
      <h3 className="text-sm font-semibold">
        {text("web.admin.requests.options.title", undefined, "Request options")}
      </h3>
      <p className="text-muted-foreground text-sm">
        {text(
          "web.admin.requests.options.hint",
          undefined,
          "Choose who can change each setting for a request. Locked settings follow the server and routing rules.",
        )}
      </p>
      <div>
        {Array.from(fields.values(), ({ key, label, options: values }) => {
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
              label={label}
              type="select"
              description={
                profilesRestricted && isQualityProfileKey(key)
                  ? undefined
                  : name
                    ? text(
                        "web.admin.requests.options.default",
                        { value: name },
                        `Default · ${name}`,
                      )
                    : text("web.admin.requests.options.serverDefault", undefined, "Server default")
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
