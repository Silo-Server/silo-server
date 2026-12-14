import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useT, type Translate } from "@/i18n";
import { NEXT_UP_OFF, nextUpPickerChoices, nextUpPickerValue } from "./nextUpPicker";

function nextUpPromptLabel(t: Translate, choice: string) {
  if (choice === NEXT_UP_OFF) return t("settings.off");
  const seconds = Number(choice);
  if (seconds <= 0) return t("settings.nextUp.atEnd");
  if (seconds % 60 === 0) {
    return t("settings.nextUp.minutesBeforeEnd", { count: seconds / 60 });
  }
  return t("settings.nextUp.secondsBeforeEnd", { count: seconds });
}

export function NextUpSelect({
  id,
  enabled,
  seconds,
  offOffered,
  disabled,
  onChange,
}: {
  id?: string;
  enabled: boolean;
  seconds: number;
  offOffered: boolean;
  disabled: boolean;
  onChange: (choice: string) => void;
}) {
  const t = useT();
  const value = nextUpPickerValue({ enabled, seconds });
  return (
    <Select value={value} disabled={disabled} onValueChange={onChange}>
      <SelectTrigger
        id={id}
        aria-label={t("settings.nextUp.title")}
        className="w-full sm:w-[220px]"
      >
        {/* Another client can store a time outside the preset choices. */}
        <SelectValue>{nextUpPromptLabel(t, value)}</SelectValue>
      </SelectTrigger>
      <SelectContent>
        {nextUpPickerChoices(offOffered).map((choice) => (
          <SelectItem key={choice} value={choice}>
            {nextUpPromptLabel(t, choice)}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}
