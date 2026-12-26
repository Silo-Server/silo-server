import { useId, useMemo, useState } from "react";
import { toast } from "sonner";
import { v2ErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group";
import { PortalContainerContext } from "@/components/ui/portal-container-context";
import { SearchableSelect } from "@/components/ui/searchable-select";
import {
  settingMutationStatus,
  useClearSettingValue,
  useSetSettingValue,
} from "@/hooks/queries/settingValues";
import { useAppLanguage, useT } from "@/i18n";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { deviceTimeZone } from "@/lib/datetime";
import { timeZoneChoiceLabel, timeZoneChoices, timeZoneName } from "@/lib/tv/timeZone";

interface TimeZoneDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** The zone the profile picked, or null while it follows the device. */
  chosen: string | null;
  /** The zone times are shown in now. */
  timeZone: string;
  /** The current time; a zone's name can depend on the season. */
  nowMs: number;
}

const IDENTITY = { scope: "profile" } as const;

/**
 * Lets the profile choose the zone Live TV shows its times in: this device's,
 * or one it names. The choice is the profile's `tv.timezone` setting, so it
 * follows the profile to its other devices.
 */
export function TimeZoneDialog({ open, onOpenChange, ...choice }: TimeZoneDialogProps) {
  const t = useT();
  // The zone list opens inside the dialog, where it can scroll.
  const [portalContainer, setPortalContainer] = useState<HTMLElement | null>(null);
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent ref={setPortalContainer} className="sm:max-w-md">
        <PortalContainerContext.Provider value={portalContainer}>
          <DialogHeader>
            <DialogTitle>{t("web.tv.timeZone.title")}</DialogTitle>
            <DialogDescription>
              {t("web.tv.timeZone.description", { label: t("web.tv.title") })}
            </DialogDescription>
          </DialogHeader>
          {/* Mounted with the dialog, so each opening starts from what is saved. */}
          <TimeZoneChoice {...choice} onDone={() => onOpenChange(false)} />
        </PortalContainerContext.Provider>
      </DialogContent>
    </Dialog>
  );
}

function TimeZoneChoice({
  chosen,
  timeZone,
  nowMs: now,
  onDone,
}: Omit<TimeZoneDialogProps, "open" | "onOpenChange"> & { onDone: () => void }) {
  const t = useT();
  useAppLanguage();
  const baseId = useId();
  const setSetting = useSetSettingValue();
  const clearSetting = useClearSettingValue();
  const [mode, setMode] = useState<"device" | "zone">(chosen ? "zone" : "device");
  const [zone, setZone] = useState(chosen ?? timeZone);
  const zones = useMemo(() => timeZoneChoices(), []);
  const saving = setSetting.isPending || clearSetting.isPending;
  const unchanged = mode === "device" ? chosen === null : chosen === zone;

  const save = () => {
    if (unchanged) {
      onDone();
      return;
    }
    if (mode === "device") {
      clearSetting.mutate(
        { key: SETTING_KEYS.TV_TIMEZONE, identity: IDENTITY },
        {
          onSuccess: onDone,
          onError: (error) => toast.error(v2ErrorText(error, t("web.tv.timeZone.saveFailed"))),
        },
      );
      return;
    }
    setSetting.mutate(
      { key: SETTING_KEYS.TV_TIMEZONE, value: zone, identity: IDENTITY },
      {
        onSuccess: onDone,
        onError: (error) => {
          // The server keeps its own list of zones and refuses a name it does
          // not have. Nothing was saved, so the times stay as they are.
          const status = settingMutationStatus(error);
          toast.error(
            status === 400 || status === 422
              ? t("web.tv.timeZone.refused", {
                  zone: timeZoneChoiceLabel(zone, now),
                  current: timeZoneName(timeZone, now),
                })
              : v2ErrorText(error, t("web.tv.timeZone.saveFailed")),
          );
        },
      },
    );
  };

  return (
    <>
      <RadioGroup
        value={mode}
        onValueChange={(value) => setMode(value === "zone" ? "zone" : "device")}
        aria-label={t("web.tv.timeZone.title")}
        className="gap-4"
      >
        <div className="flex items-start gap-3">
          <RadioGroupItem id={`${baseId}-device`} value="device" className="mt-0.5" />
          <label htmlFor={`${baseId}-device`} className="min-w-0 text-sm">
            <span className="block font-medium">{t("web.tv.timeZone.device")}</span>
            <span className="text-muted-foreground block">
              {timeZoneName(deviceTimeZone(), now)}
            </span>
          </label>
        </div>
        <div className="flex items-start gap-3">
          <RadioGroupItem id={`${baseId}-zone`} value="zone" className="mt-0.5" />
          <div className="min-w-0 flex-1 space-y-2">
            <label htmlFor={`${baseId}-zone`} className="block text-sm font-medium">
              {t("web.tv.timeZone.specific")}
            </label>
            {/* The label above is the choice's; the picker beside it has a name of its own. */}
            <label className="block">
              <span className="sr-only">{t("web.tv.timeZone.specific")}</span>
              <SearchableSelect
                options={zones}
                value={zone}
                onChange={(value) => {
                  if (!value) return;
                  setZone(value);
                  setMode("zone");
                }}
                getLabel={(value) => timeZoneChoiceLabel(value, now)}
                placeholder={t("web.tv.timeZone.specific")}
                disabled={saving}
              />
            </label>
          </div>
        </div>
      </RadioGroup>
      <DialogFooter>
        <Button type="button" variant="outline" onClick={onDone}>
          {t("common.cancel")}
        </Button>
        <Button type="button" disabled={saving} onClick={save}>
          {t("common.save")}
        </Button>
      </DialogFooter>
    </>
  );
}
