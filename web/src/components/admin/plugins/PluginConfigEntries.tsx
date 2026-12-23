import { useRef, useState } from "react";
import { Plus } from "lucide-react";

import type { PluginConfigSchema, PluginInstallation } from "@/api/types";
import {
  Accordion,
  AccordionContent,
  AccordionItem,
  AccordionTrigger,
} from "@/components/ui/accordion";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";

import { configTitle, repeatedEntries } from "./configSchemaAdminForm";
import { NEW_ENTRY, PluginConfigEntry } from "./PluginConfigEntry";

const NEW_ENTRY_ATTRIBUTE = "data-new-entry";

/**
 * A setting of a plugin there can be several of, such as one entry for each
 * server. Each is checked, saved and removed on its own.
 */
export function PluginConfigEntries({
  installation,
  schema,
  onDirtyChange,
}: {
  installation: PluginInstallation;
  schema: PluginConfigSchema;
  /** `key` is the entry's own. */
  onDirtyChange?: (key: string, dirty: boolean) => void;
}) {
  const t = useT();
  const newKey = `${schema.key}/${NEW_ENTRY}`;
  const [adding, setAdding] = useState(false);
  const boxRef = useRef<HTMLDivElement>(null);
  const addRef = useRef<HTMLButtonElement>(null);
  const [open, setOpen] = useState<string[]>([]);
  // An entry stays in place once opened, so closing it drops no edits.
  const [opened, setOpened] = useState<ReadonlySet<string>>(new Set());
  const entries = repeatedEntries(installation, schema);
  const shown = adding
    ? [...entries, { key: newKey, name: t("web.admin.plugins.configForm.newEntry") }]
    : entries;

  function show(keys: string[]) {
    setOpen(keys);
    setOpened((current) => new Set([...current, ...keys]));
  }

  return (
    <div ref={boxRef} className="space-y-3">
      {shown.length > 0 ? (
        <Accordion type="multiple" value={open} onValueChange={show}>
          {shown.map(({ key, name }) => (
            <AccordionItem key={key} value={key}>
              <AccordionTrigger>
                <span dir="auto" className="min-w-0 flex-1 wrap-anywhere">
                  {name}
                </span>
              </AccordionTrigger>
              <AccordionContent
                forceMount={opened.has(key) ? true : undefined}
                hidden={!open.includes(key)}
                {...(key === newKey && { [NEW_ENTRY_ATTRIBUTE]: "" })}
              >
                <PluginConfigEntry
                  installation={installation}
                  schema={schema}
                  entry={{ id: key.slice(schema.key.length + 1), name }}
                  onDirtyChange={(dirty) => onDirtyChange?.(key, dirty)}
                  onClosed={() => {
                    setAdding(false);
                    // The form that had the focus is gone.
                    requestAnimationFrame(() => addRef.current?.focus());
                  }}
                />
              </AccordionContent>
            </AccordionItem>
          ))}
        </Accordion>
      ) : (
        <p className="text-muted-foreground text-sm">
          {t("web.admin.plugins.configForm.noEntries")}
        </p>
      )}
      <Button
        ref={addRef}
        type="button"
        size="sm"
        variant="outline"
        disabled={adding}
        aria-label={t("web.admin.plugins.configForm.addEntryTo", { name: configTitle(schema) })}
        onClick={() => {
          setAdding(true);
          show([...open, newKey]);
          requestAnimationFrame(() =>
            boxRef.current?.querySelector<HTMLElement>(`[${NEW_ENTRY_ATTRIBUTE}] input`)?.focus(),
          );
        }}
      >
        <Plus aria-hidden="true" />
        {t("web.admin.plugins.configForm.addEntry")}
      </Button>
    </div>
  );
}
