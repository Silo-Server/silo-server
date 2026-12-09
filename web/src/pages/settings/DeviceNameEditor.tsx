import { useState } from "react";
import { toast } from "sonner";

import type { UserDevice } from "@/api/types";
import { v2ErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { useRenameDevice, type DeviceTarget } from "@/hooks/queries/devices";
import { useT } from "@/i18n";
import { isImeComposing } from "@/lib/imeComposition";

/**
 * Names the device in place of its heading. Saving an empty field clears the
 * chosen name, so the device shows the name it reports again.
 */
export function DeviceNameEditor({
  device,
  target,
  onDone,
}: {
  device: UserDevice;
  target: DeviceTarget;
  onDone: () => void;
}) {
  const t = useT();
  const rename = useRenameDevice();
  const [value, setValue] = useState(device.custom_name ?? "");

  const save = () => {
    const name = value.trim() || null;
    if (name === (device.custom_name ?? null)) {
      onDone();
      return;
    }
    rename.mutate(
      { device: target, name },
      {
        onSuccess: () => {
          toast.success(
            name ? t("web.settings.device.renamed") : t("web.settings.device.nameReset"),
          );
          onDone();
        },
        onError: (error) => toast.error(v2ErrorText(error, t("web.settings.device.renameFailed"))),
      },
    );
  };

  return (
    <form
      className="flex flex-col gap-2 sm:flex-row sm:items-center"
      onSubmit={(event) => {
        event.preventDefault();
        save();
      }}
    >
      <Input
        aria-label={t("web.settings.device.nameLabel")}
        autoFocus
        value={value}
        placeholder={device.device_name || t("web.settings.device.nameLabel")}
        // The server counts code points, not the UTF-16 units maxLength
        // counts, so an emoji takes one of the 120 rather than two.
        onChange={(event) => setValue(Array.from(event.target.value).slice(0, 120).join(""))}
        onKeyDown={(event) => {
          // Closing mid-save would drop the result, error included.
          if (event.key === "Escape" && !rename.isPending && !isImeComposing(event)) onDone();
        }}
        className="h-11 sm:h-8 sm:max-w-xs"
      />
      <div className="flex gap-2">
        <Button
          type="submit"
          className="max-sm:min-h-[max(2.75rem,calc(1lh+2px))] sm:h-8"
          disabled={rename.isPending}
        >
          {rename.isPending ? t("web.settings.device.saving") : t("common.save")}
        </Button>
        <Button
          type="button"
          variant="ghost"
          className="max-sm:min-h-[max(2.75rem,calc(1lh+2px))] sm:h-8"
          disabled={rename.isPending}
          onClick={onDone}
        >
          {t("common.cancel")}
        </Button>
      </div>
    </form>
  );
}
