import { useRef, type KeyboardEvent } from "react";
import { readingArrowKey } from "@/lib/direction";

export interface ColorPaletteProps {
  colors: { hex: string; label: string }[];
  selected: string;
  onChange: (hex: string) => void;
  disabled?: boolean;
  labelId?: string;
  descriptionId?: string;
}

export function ColorPalette({
  colors,
  selected,
  onChange,
  disabled,
  labelId,
  descriptionId,
}: ColorPaletteProps) {
  const buttonRefs = useRef<(HTMLButtonElement | null)[]>([]);
  const normalizedSelected = selected.toLowerCase();
  const selectedIndex = colors.findIndex((color) => color.hex.toLowerCase() === normalizedSelected);
  const tabbableIndex = selectedIndex >= 0 ? selectedIndex : 0;

  function handleKeyDown(event: KeyboardEvent<HTMLButtonElement>, index: number) {
    if (disabled || colors.length === 0) return;
    if (event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
    const key = readingArrowKey(event);
    let step = 0;
    if (key === "ArrowRight" || key === "ArrowDown") {
      step = 1;
    } else if (key === "ArrowLeft" || key === "ArrowUp") {
      step = -1;
    } else {
      return;
    }
    event.preventDefault();
    const nextIndex = (index + step + colors.length) % colors.length;
    const nextColor = colors[nextIndex];
    if (!nextColor) return;
    onChange(nextColor.hex);
    buttonRefs.current[nextIndex]?.focus();
  }

  return (
    <div
      role="radiogroup"
      aria-labelledby={labelId}
      aria-describedby={descriptionId}
      className={`flex flex-wrap gap-2 ${disabled ? "opacity-40" : ""}`}
    >
      {colors.map((color, index) => {
        const isSelected = index === selectedIndex;
        return (
          <button
            key={color.hex}
            ref={(el) => {
              buttonRefs.current[index] = el;
            }}
            type="button"
            role="radio"
            aria-checked={isSelected}
            tabIndex={disabled ? undefined : index === tabbableIndex ? 0 : -1}
            data-slot="color-swatch"
            title={color.label}
            aria-label={color.label}
            onClick={() => onChange(color.hex)}
            onKeyDown={(event) => handleKeyDown(event, index)}
            disabled={disabled}
            // The selected mark sits on the page, past a gap, so it stays
            // visible whatever the swatch's own color is.
            className={`h-7 w-7 rounded-full transition-transform hover:scale-110 ${
              isSelected ? "ring-primary ring-offset-background ring-2 ring-offset-2" : ""
            } ${color.hex === "#000000" ? "inset-ring inset-ring-white/20" : ""}`}
            style={{ backgroundColor: color.hex }}
          />
        );
      })}
    </div>
  );
}
