import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useT } from "@/i18n";

import { REFRESH_CHOICES } from "./liveLogic";
import { refreshEveryText } from "./liveText";

/** How often a lineup or a guide is read again. A stored value the menu lacks stays on offer. */
export function RefreshEveryField({
  id,
  value,
  onChange,
  help,
}: {
  id: string;
  value: number;
  onChange: (seconds: number) => void;
  help: string;
}) {
  const t = useT();
  const choices = [...new Set<number>([...REFRESH_CHOICES, value])].sort((a, b) => a - b);
  return (
    <div className="min-w-0 space-y-1.5">
      <Label htmlFor={id}>{t("web.admin.tv.live.field.refreshEvery")}</Label>
      <Select value={String(value)} onValueChange={(next) => onChange(Number(next))}>
        <SelectTrigger id={id} className="w-56 max-w-full" aria-describedby={`${id}-help`}>
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          {choices.map((seconds) => (
            <SelectItem key={seconds} value={String(seconds)}>
              {refreshEveryText(t, seconds)}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      <p id={`${id}-help`} className="text-muted-foreground text-xs">
        {help}
      </p>
    </div>
  );
}
