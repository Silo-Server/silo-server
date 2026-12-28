import { Button } from "@/components/ui/button";
import { DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { useT } from "@/i18n";
import { ChoiceCard } from "@/pages/admin/autoscan/ChoiceCard";
import type { RulePreset, RulePresetId } from "./requestRoutingPresets";

/** The common rules to start from, and one to build from scratch. */
export function RulePresetPicker({
  presets,
  inUse,
  onPick,
  onCancel,
}: {
  presets: readonly RulePreset[];
  /** Presets there is a rule for already. */
  inUse: ReadonlySet<RulePresetId>;
  /** null picks a custom rule. */
  onPick: (preset: RulePreset | null) => void;
  onCancel: () => void;
}) {
  const t = useT();
  return (
    <>
      <DialogHeader>
        <DialogTitle>{t("web.admin.settings.requests.presets.title")}</DialogTitle>
        <DialogDescription>
          {t("web.admin.settings.requests.presets.description")}
        </DialogDescription>
      </DialogHeader>
      <div className="grid gap-2 sm:grid-cols-2">
        {presets.map((preset) => (
          <ChoiceCard
            key={preset.id}
            title={preset.name}
            description={preset.description}
            badge={
              inUse.has(preset.id)
                ? t("web.admin.settings.requests.presets.alreadyAdded")
                : undefined
            }
            selected={false}
            onSelect={() => onPick(preset)}
          />
        ))}
        <ChoiceCard
          title={t("web.admin.settings.requests.presets.custom")}
          description={t("web.admin.settings.requests.presets.customDescription")}
          selected={false}
          onSelect={() => onPick(null)}
        />
      </div>
      <DialogFooter>
        <Button type="button" variant="outline" onClick={onCancel}>
          {t("common.cancel")}
        </Button>
      </DialogFooter>
    </>
  );
}
