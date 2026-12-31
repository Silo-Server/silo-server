import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { useT } from "@/i18n";

/**
 * Switch for a new webhook destination that takes Discord's webhook body on a
 * host Silo doesn't recognize as Discord. Discord's own URLs are detected by
 * the server, so they don't need it.
 */
export function DiscordFormatField({
  id,
  checked,
  onCheckedChange,
}: {
  id: string;
  checked: boolean;
  onCheckedChange: (checked: boolean) => void;
}) {
  const t = useT();
  return (
    <div className="flex items-center justify-between gap-3">
      <Label htmlFor={id}>{t("web.settings.notifications.webhooks.discordFormat")}</Label>
      <Switch id={id} checked={checked} onCheckedChange={onCheckedChange} />
    </div>
  );
}
