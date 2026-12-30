import { useEffect, useId, useState } from "react";
import { Copy, Download } from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Label } from "@/components/ui/label";
import { useAuth } from "@/hooks/useAuth";
import { useServerBranding } from "@/hooks/useServerBranding";
import { useT } from "@/i18n";
import { copyTextToClipboard } from "@/lib/clipboard";

const FILE_NAME = "silo-recovery-codes.txt";

function saveTextFile(text: string) {
  const url = URL.createObjectURL(new Blob([text], { type: "text/plain;charset=utf-8" }));
  const anchor = document.createElement("a");
  anchor.href = url;
  anchor.download = FILE_NAME;
  document.body.appendChild(anchor);
  anchor.click();
  anchor.remove();
  URL.revokeObjectURL(url);
}

/**
 * The recovery codes, which the server answers only once: the dialog around
 * them stays open until the person says they are saved, and leaving the page
 * asks first.
 */
export function RecoveryCodes({ codes, onDone }: { codes: readonly string[]; onDone: () => void }) {
  const t = useT();
  const { user } = useAuth();
  const { serverName } = useServerBranding();
  const [saved, setSaved] = useState(false);
  const savedId = useId();

  useEffect(() => {
    const warn = (event: BeforeUnloadEvent) => event.preventDefault();
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, []);

  async function copy() {
    try {
      await copyTextToClipboard(codes.join("\n"));
      toast.success(t("web.settings.twoStep.codes.copied"));
    } catch {
      toast.error(t("web.settings.twoStep.copyFailed"));
    }
  }

  function download() {
    const heading = t("web.settings.twoStep.codes.file", {
      username: user?.username ?? "",
      server: serverName,
    });
    saveTextFile(
      [heading, t("web.settings.twoStep.codes.fileHint"), "", ...codes, ""].join("\r\n"),
    );
  }

  return (
    <>
      <DialogHeader>
        <DialogTitle>{t("web.settings.twoStep.codes.title")}</DialogTitle>
        <DialogDescription>{t("web.settings.twoStep.codes.description")}</DialogDescription>
      </DialogHeader>
      <ul
        aria-label={t("web.settings.twoStep.codes.list")}
        className="border-border bg-muted/40 grid grid-cols-1 gap-x-6 gap-y-1.5 rounded-md border p-4 text-center font-mono text-sm sm:grid-cols-2"
      >
        {codes.map((code) => (
          <li key={code}>
            <code dir="ltr">{code}</code>
          </li>
        ))}
      </ul>
      <div className="flex flex-wrap gap-2">
        <Button type="button" variant="outline" onClick={() => void copy()}>
          <Copy data-icon="inline-start" aria-hidden="true" />
          {t("web.settings.twoStep.codes.copy")}
        </Button>
        <Button type="button" variant="outline" onClick={download}>
          <Download data-icon="inline-start" aria-hidden="true" />
          {t("web.settings.twoStep.codes.download")}
        </Button>
      </div>
      <div className="flex items-center gap-3">
        <Checkbox
          id={savedId}
          checked={saved}
          onCheckedChange={(checked) => setSaved(checked === true)}
        />
        <Label htmlFor={savedId} className="font-normal">
          {t("web.settings.twoStep.codes.saved")}
        </Label>
      </div>
      <DialogFooter>
        <Button type="button" disabled={!saved} onClick={onDone}>
          {t("common.done")}
        </Button>
      </DialogFooter>
    </>
  );
}
