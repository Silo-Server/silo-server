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
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { PROGRAM_KINDS } from "@/lib/tv/programKind";

import { knownProgramKind, type ChannelProgramKind } from "./tvDrafts";
import { TvFieldError } from "./tvPresentation";

/** The menu's value for "worked out": an empty one is not a menu item. */
const AUTO = "auto";

/** What every program on a channel is, over what the guide or the server says. */
export function ProgramKindField({
  value,
  error,
  onChange,
}: {
  value: ChannelProgramKind;
  error?: string;
  onChange: (kind: ChannelProgramKind) => void;
}) {
  const t = useT();
  const id = useId();
  return (
    <div className="min-w-0 space-y-1.5">
      <Label htmlFor={id}>{t("web.admin.tv.channels.field.programKind")}</Label>
      <Select
        value={value || AUTO}
        onValueChange={(next) => onChange(next === AUTO ? "" : knownProgramKind(next))}
      >
        <SelectTrigger
          id={id}
          className="w-full max-w-56"
          aria-invalid={error ? true : undefined}
          aria-describedby={error ? `${id}-error ${id}-help` : `${id}-help`}
        >
          <SelectValue />
        </SelectTrigger>
        <SelectContent className={TOUCH_TARGETS}>
          <SelectItem value={AUTO}>{t("web.admin.tv.channels.field.programKindAuto")}</SelectItem>
          {PROGRAM_KINDS.map((kind) => (
            <SelectItem key={kind} value={kind}>
              {t(`web.tv.kind.${kind}`)}
            </SelectItem>
          ))}
          <SelectItem value="none">{t("web.admin.tv.channels.field.programKindNone")}</SelectItem>
        </SelectContent>
      </Select>
      <p id={`${id}-help`} className="text-muted-foreground text-xs">
        {t("web.admin.tv.channels.field.programKindHelp")}
      </p>
      <TvFieldError id={`${id}-error`}>{error}</TvFieldError>
    </div>
  );
}
