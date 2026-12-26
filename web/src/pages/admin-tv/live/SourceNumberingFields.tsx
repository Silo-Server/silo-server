import { useId } from "react";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useT } from "@/i18n";
import { TvFieldError } from "../tvPresentation";
import type { SourceDetails } from "./liveLogic";

export function SourceNumberingFields({
  mode,
  startId,
  start,
  error,
  onModeChange,
  onStartChange,
}: {
  mode: SourceDetails["numberMode"];
  startId: string;
  start: string;
  error?: string;
  onModeChange: (mode: SourceDetails["numberMode"]) => void;
  onStartChange: (value: string) => void;
}) {
  const t = useT();
  const numbersId = useId();
  return (
    <>
      <div className="min-w-0 space-y-1.5">
        <Label htmlFor={numbersId}>{t("web.admin.tv.live.field.numbers")}</Label>
        <Select
          value={mode}
          onValueChange={(next) =>
            onModeChange(next === "ignore" || next === "list_order" ? next : "source")
          }
        >
          <SelectTrigger
            id={numbersId}
            className="w-72 max-w-full"
            aria-describedby={`${numbersId}-help`}
          >
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="source">{t("web.admin.tv.live.field.numbersSource")}</SelectItem>
            <SelectItem value="ignore">{t("web.admin.tv.live.field.numbersIgnore")}</SelectItem>
            <SelectItem value="list_order">
              {t("web.admin.tv.live.field.numbersListOrder")}
            </SelectItem>
          </SelectContent>
        </Select>
        <p id={`${numbersId}-help`} className="text-muted-foreground text-xs">
          {t("web.admin.tv.live.field.numbersHelp")}
        </p>
      </div>

      {mode === "list_order" ? (
        <div className="min-w-0 space-y-1.5">
          <Label htmlFor={startId}>{t("web.admin.tv.live.field.numberStart")}</Label>
          <Input
            id={startId}
            inputMode="numeric"
            value={start}
            className="w-32"
            aria-invalid={error ? true : undefined}
            aria-describedby={error ? `${startId}-error ${startId}-help` : `${startId}-help`}
            onChange={(event) => onStartChange(event.target.value)}
          />
          <TvFieldError id={`${startId}-error`}>{error}</TvFieldError>
          <p id={`${startId}-help`} className="text-muted-foreground max-w-xl text-xs">
            {t("web.admin.tv.live.field.numberStartHelp")}
          </p>
        </div>
      ) : null}
    </>
  );
}
