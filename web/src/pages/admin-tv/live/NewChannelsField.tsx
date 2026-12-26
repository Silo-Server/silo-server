import { useId } from "react";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useT } from "@/i18n";
import type { SourceDetails } from "./liveLogic";

export function NewChannelsField({
  value,
  onChange,
}: {
  value: SourceDetails["newChannels"];
  onChange: (next: SourceDetails["newChannels"]) => void;
}) {
  const newChannelsId = useId();
  const t = useT();
  return (
    <div className="min-w-0 space-y-1.5">
      <Label htmlFor={newChannelsId}>{t("web.admin.tv.live.field.newChannels")}</Label>
      <Select
        value={value}
        onValueChange={(next) => onChange(next === "on" || next === "groups" ? next : "off")}
      >
        <SelectTrigger
          id={newChannelsId}
          className="w-80 max-w-full"
          aria-describedby={`${newChannelsId}-help`}
        >
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          <SelectItem value="off">{t("web.admin.tv.live.field.newChannelsOff")}</SelectItem>
          <SelectItem value="on">{t("web.admin.tv.live.field.newChannelsOn")}</SelectItem>
          <SelectItem value="groups">{t("web.admin.tv.live.field.newChannelsGroups")}</SelectItem>
        </SelectContent>
      </Select>
      <p id={`${newChannelsId}-help`} className="text-muted-foreground max-w-xl text-xs">
        {t("web.admin.tv.live.field.newChannelsHelp")}
      </p>
    </div>
  );
}
