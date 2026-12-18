import type { RequestVersionPolicy } from "@/api/types";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useVersionLabel } from "@/hooks/useVersionLabel";
import { useT } from "@/i18n";

export function RequestVersionPolicyFields({
  policy,
  onChange,
  disabled,
  server = false,
}: {
  policy: RequestVersionPolicy;
  onChange: (policy: RequestVersionPolicy) => void;
  disabled?: boolean;
  server?: boolean;
}) {
  const t = useT();
  const versionLabel = useVersionLabel();
  const access = t("web.requests.versions.access");
  const approval = t("web.requests.versions.approvalMode");
  const inherit = t("web.requests.versions.inherit");
  return (
    <div className="min-w-0 space-y-3">
      {!server && <h4 className="text-sm font-medium">{t("web.requests.versions.title")}</h4>}
      <div className="divide-border @container divide-y rounded-lg border px-3">
        {(["standard", "uhd"] as const).map((version) => {
          const name = versionLabel(version);
          const current = policy[version];
          return (
            <div
              key={version}
              className="grid min-w-0 grid-cols-2 items-center gap-2 py-3 @md:grid-cols-[minmax(5rem,1fr)_1fr_1fr] @md:gap-4"
            >
              <span className="col-span-2 text-sm font-medium @md:col-span-1">{name}</span>
              {(["allowed", "require_approval"] as const).map((field) => {
                const allow = field === "allowed";
                const label = allow ? access : approval;
                const value = current?.[field];
                function edit(next: string) {
                  const entry = { ...current };
                  if (next === "inherit") delete entry[field];
                  else entry[field] = next === "true";
                  const updated = { ...policy, [version]: entry };
                  if (!Object.keys(entry).length) delete updated[version];
                  onChange(updated);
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
                        aria-label={[name, label].join(" · ")}
                        className="w-full min-w-0"
                      >
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="inherit">
                          {!server
                            ? inherit
                            : allow
                              ? t("web.requests.versions.off")
                              : t("web.requests.versions.usual")}
                        </SelectItem>
                        <SelectItem value="true">
                          {allow
                            ? t("web.requests.versions.allow")
                            : t("web.requests.versions.manual")}
                        </SelectItem>
                        <SelectItem value="false">
                          {allow
                            ? t("web.requests.versions.block")
                            : t("web.requests.versions.auto")}
                        </SelectItem>
                      </SelectContent>
                    </Select>
                  </div>
                );
              })}
            </div>
          );
        })}
      </div>
      {!server && (
        <p className="text-muted-foreground text-xs">{t("web.requests.versions.inheritHelp")}</p>
      )}
    </div>
  );
}
