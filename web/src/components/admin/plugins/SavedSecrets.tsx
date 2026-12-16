import type { PluginAdminFormField } from "@/api/types";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";
import { humanizeConfigKey } from "./configSchemaAdminForm";

/**
 * Lists the secrets that hold a saved value. Each one that isn't required or
 * locked can be marked to be cleared on save, and unmarked again.
 */
export function SavedSecretsList({
  fields,
  savedSecrets,
  clearing,
  locked = [],
  onToggle,
}: {
  fields: readonly PluginAdminFormField[];
  savedSecrets: readonly string[];
  clearing: ReadonlySet<string>;
  locked?: readonly string[];
  onToggle: (key: string) => void;
}) {
  const t = useT();
  if (savedSecrets.length === 0) return null;
  return (
    <div className="space-y-2 rounded-md border border-dashed p-2.5">
      {savedSecrets.map((key) => {
        const field = fields.find((candidate) => candidate.key === key);
        const isLocked = locked.includes(key);
        const cleared = !isLocked && clearing.has(key);
        const required = field?.required === true;
        return (
          <div key={key} className="flex items-center justify-between gap-3 text-xs">
            <span className={cleared ? "text-destructive" : "text-muted-foreground"}>
              {t("web.admin.plugins.configForm.savedSecretStatus", {
                label: field?.label || humanizeConfigKey(key),
                state: cleared ? "cleared" : "saved",
                required: required ? "yes" : "no",
              })}
            </span>
            {!required && !isLocked ? (
              <Button type="button" size="xs" variant="ghost" onClick={() => onToggle(key)}>
                {cleared
                  ? t("web.admin.plugins.configForm.keepSecret")
                  : t("web.admin.plugins.configForm.clearSecret")}
              </Button>
            ) : null}
          </div>
        );
      })}
    </div>
  );
}
