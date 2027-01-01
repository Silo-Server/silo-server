import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";

import type { PluginConfigSchema, PluginInstallation } from "@/api/types";
import { configTitle, isConfigured } from "@/components/admin/plugins/configSchemaAdminForm";
import { PluginConfigEntry } from "@/components/admin/plugins/PluginConfigEntry";
import {
  Accordion,
  AccordionContent,
  AccordionItem,
  AccordionTrigger,
} from "@/components/ui/accordion";
import { adminKeys, requestKeys } from "@/hooks/queries/keys";
import { useReportUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { useT } from "@/i18n";
import { FieldGroup } from "./FieldGroup";

/**
 * The settings of the plugin that runs requests, such as the servers it orders
 * from. Each entry is checked and saved on its own.
 */
export function RequestPluginSettingsGroup({ installation }: { installation: PluginInstallation }) {
  const t = useT();
  const queryClient = useQueryClient();
  const [dirty, setDirty] = useState<ReadonlySet<string>>(new Set());
  useReportUnsavedChanges(dirty.size > 0);
  const entries = installation.global_config_schema;
  // With nothing set up yet, the first entry is where to start.
  const [open, setOpen] = useState<string[]>(() => {
    const first = entries[0];
    return first && !entries.some((entry) => isConfigured(installation, entry.key))
      ? [first.key]
      : [];
  });
  // An entry stays in place once opened, so closing it drops no edits.
  const [opened, setOpened] = useState<ReadonlySet<string>>(new Set(open));

  function track(entry: PluginConfigSchema, changed: boolean) {
    setDirty((current) => {
      if (current.has(entry.key) === changed) return current;
      const next = new Set(current);
      if (changed) next.add(entry.key);
      else next.delete(entry.key);
      return next;
    });
    if (changed) return;
    // What can be requested, and which permissions there are, follow the settings.
    void queryClient.invalidateQueries({ queryKey: adminKeys.requestSystem() });
    void queryClient.invalidateQueries({ queryKey: requestKeys.all });
    void queryClient.invalidateQueries({ queryKey: adminKeys.requestsRoot() });
  }

  return (
    <FieldGroup label={t("web.admin.settings.requests.system.openSettings")} dirty={dirty.size > 0}>
      <Accordion
        type="multiple"
        value={open}
        onValueChange={(next) => {
          setOpen(next);
          setOpened((current) => new Set([...current, ...next]));
        }}
      >
        {entries.map((entry) => (
          <AccordionItem key={entry.key} value={entry.key}>
            <AccordionTrigger>
              <span className="flex min-w-0 flex-1 flex-wrap items-baseline gap-x-3 gap-y-0.5">
                <span>{configTitle(entry)}</span>
                <span className="text-muted-foreground text-xs font-normal">
                  {isConfigured(installation, entry.key)
                    ? entry.description
                    : t("web.admin.plugins.configForm.notSetUp")}
                </span>
              </span>
            </AccordionTrigger>
            <AccordionContent
              forceMount={opened.has(entry.key) ? true : undefined}
              hidden={!open.includes(entry.key)}
            >
              <PluginConfigEntry
                installation={installation}
                schema={entry}
                onDirtyChange={(changed) => track(entry, changed)}
              />
            </AccordionContent>
          </AccordionItem>
        ))}
      </Accordion>
    </FieldGroup>
  );
}
