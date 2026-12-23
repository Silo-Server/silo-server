import { useState } from "react";

import type { PluginConfigSchema, PluginInstallation } from "@/api/types";
import {
  configTitle,
  isConfigured,
  repeatedEntries,
} from "@/components/admin/plugins/configSchemaAdminForm";
import { PluginConfigEntries } from "@/components/admin/plugins/PluginConfigEntries";
import { PluginConfigEntry } from "@/components/admin/plugins/PluginConfigEntry";
import {
  Accordion,
  AccordionContent,
  AccordionItem,
  AccordionTrigger,
} from "@/components/ui/accordion";
import { useReportUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { FieldGroup } from "./FieldGroup";

/**
 * The settings of the plugin that runs requests, such as the servers it orders
 * from. Each entry is checked and saved on its own.
 */
export function RequestPluginSettingsGroup({ installation }: { installation: PluginInstallation }) {
  const t = useT();
  const [dirty, setDirty] = useState<ReadonlySet<string>>(new Set());
  useReportUnsavedChanges(dirty.size > 0);
  const entries = installation.global_config_schema;
  // With nothing set up yet, the first entry is where to start.
  const [open, setOpen] = useState<string[]>(() => {
    const first = entries[0];
    const isSetUp = (entry: PluginConfigSchema) =>
      isConfigured(installation, entry.key) || repeatedEntries(installation, entry).length > 0;
    return first && !entries.some(isSetUp) ? [first.key] : [];
  });
  // An entry stays in place once opened, so closing it drops no edits.
  const [opened, setOpened] = useState<ReadonlySet<string>>(new Set(open));

  function track(key: string, changed: boolean) {
    setDirty((current) => {
      if (current.has(key) === changed) return current;
      const next = new Set(current);
      if (changed) next.add(key);
      else next.delete(key);
      return next;
    });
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
                  {entry.repeatable ? (
                    <EntryNames installation={installation} schema={entry} />
                  ) : isConfigured(installation, entry.key) ? (
                    entry.description
                  ) : (
                    t("web.admin.plugins.configForm.notSetUp")
                  )}
                </span>
              </span>
            </AccordionTrigger>
            <AccordionContent
              forceMount={opened.has(entry.key) ? true : undefined}
              hidden={!open.includes(entry.key)}
            >
              {entry.repeatable ? (
                <div className="space-y-2">
                  {entry.description ? (
                    <p className="text-muted-foreground text-xs">{entry.description}</p>
                  ) : null}
                  <PluginConfigEntries
                    installation={installation}
                    schema={entry}
                    onDirtyChange={track}
                  />
                </div>
              ) : (
                <PluginConfigEntry
                  installation={installation}
                  schema={entry}
                  onDirtyChange={(changed) => track(entry.key, changed)}
                />
              )}
            </AccordionContent>
          </AccordionItem>
        ))}
      </Accordion>
    </FieldGroup>
  );
}

/** Which of a setting there can be several of there are, while it is closed. */
function EntryNames({
  installation,
  schema,
}: {
  installation: PluginInstallation;
  schema: PluginConfigSchema;
}) {
  const t = useT();
  const names = repeatedEntries(installation, schema).map((entry) => entry.name);
  return names.length > 0 ? joinList(names) : t("web.admin.plugins.configForm.noEntries");
}
