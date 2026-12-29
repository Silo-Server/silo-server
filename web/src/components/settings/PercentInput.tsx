import { Input } from "@/components/ui/input";
import { usePercentDraft } from "@/hooks/usePercentDraft";
import { useT } from "@/i18n";
import { isImeComposing } from "@/lib/imeComposition";

/** A typed percentage value (1-100). A slider makes the low end — where a few
 * percent is the difference between legible and invisible — fiddly to hit;
 * typing the number directly doesn't have that problem. */
export function PercentInput({
  value,
  onChange,
  min = 1,
  disabled,
  id,
  descriptionId,
}: {
  value: number;
  onChange: (v: number) => void;
  min?: number;
  disabled?: boolean;
  id?: string;
  descriptionId?: string;
}) {
  const t = useT();
  const { draft, setDraft, commit } = usePercentDraft(value, min, onChange);

  return (
    <div className="flex items-center gap-2">
      <Input
        id={id}
        aria-describedby={descriptionId}
        type="number"
        inputMode="numeric"
        min={min}
        max={100}
        disabled={disabled}
        value={draft}
        onChange={(e) => setDraft(e.target.value)}
        onBlur={(e) => commit(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "Enter" && !isImeComposing(e)) e.currentTarget.blur();
        }}
        className="w-20 [appearance:textfield] text-end [&::-webkit-inner-spin-button]:appearance-none [&::-webkit-outer-spin-button]:appearance-none"
      />
      <span className="text-muted-foreground text-sm">
        {t("web.settings.subtitleAppearance.percentSign")}
      </span>
    </div>
  );
}
