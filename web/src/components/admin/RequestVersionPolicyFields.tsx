import type { RequestVersionPolicy } from "@/api/types";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useVersionLabel } from "@/hooks/useVersionLabel";
import { useServerText } from "@/i18n";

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
  const text = useServerText();
  const versionLabel = useVersionLabel();
  const access = text("web.requests.versions.access", undefined, "Allow requests");
  const approval = text("web.requests.versions.approvalMode", undefined, "Approval");
  const inherit = text("web.requests.versions.inherit", undefined, "Inherit");
  return (
    <div className="min-w-0 space-y-3">
      {!server && (
        <h4 className="text-sm font-medium">
          {text("web.requests.versions.title", undefined, "Request versions")}
        </h4>
      )}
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
                              ? text("web.requests.versions.off", undefined, "Off by default")
                              : text("web.requests.versions.usual", undefined, "Usual rules")}
                        </SelectItem>
                        <SelectItem value="true">
                          {allow
                            ? text("web.requests.versions.allow", undefined, "Allow")
                            : text("web.requests.versions.manual", undefined, "Required")}
                        </SelectItem>
                        <SelectItem value="false">
                          {allow
                            ? text("web.requests.versions.block", undefined, "Block")
                            : text("web.requests.versions.auto", undefined, "Automatic")}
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
        <p className="text-muted-foreground text-xs">
          {text(
            "web.requests.versions.inheritHelp",
            undefined,
            "Inherit uses the group or server setting. Manual approval here still applies unless you explicitly choose Automatic for a version. Playback is unchanged.",
          )}
        </p>
      )}
    </div>
  );
}
