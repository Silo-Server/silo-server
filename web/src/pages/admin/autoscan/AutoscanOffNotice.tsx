import { AlertTriangle } from "lucide-react";

import { Button } from "@/components/ui/button";
import { useAutoscanSwitch } from "@/hooks/queries/useAutoscan";
import { useT, type MessageKey } from "@/i18n";

/**
 * Says that Autoscan is off, with a button to turn it on. Sources can be added
 * and look set up while it is off, but nothing they report is scanned. Renders
 * nothing while Autoscan is on or its settings haven't loaded.
 */
export function AutoscanOffNotice({ messageId }: { messageId: MessageKey }) {
  const t = useT();
  const autoscan = useAutoscanSwitch();
  if (autoscan.enabled !== false) return null;
  return (
    <div
      role="status"
      className="border-warning/40 bg-warning/10 flex flex-col gap-3 rounded-lg border px-4 py-3 sm:flex-row sm:items-center sm:justify-between"
    >
      <div className="flex min-w-0 items-start gap-2.5">
        <AlertTriangle aria-hidden className="text-warning mt-0.5 size-4 shrink-0" />
        <div className="min-w-0 space-y-0.5 text-sm">
          <p className="font-medium">{t("web.admin.autoscan.off.title")}</p>
          <p className="text-muted-foreground">{t(messageId)}</p>
        </div>
      </div>
      <Button
        type="button"
        size="sm"
        className="shrink-0 self-start sm:self-center"
        disabled={autoscan.isPending}
        onClick={() => autoscan.setEnabled(true)}
      >
        {t("web.admin.autoscan.off.turnOn")}
      </Button>
    </div>
  );
}
