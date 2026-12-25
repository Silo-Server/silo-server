import { useEffect, useRef } from "react";

interface BulkSelectionCheckboxProps {
  label: string;
  selected: boolean;
  onSelectionChange: (checked: boolean, extendRange: boolean) => void;
  /** Some of what the box stands for is selected, not all: shown as mixed. */
  partial?: boolean;
  /** The box cannot be changed now; it says so to the keyboard and to a screen reader. */
  disabled?: boolean;
}

export function BulkSelectionCheckbox({
  label,
  selected,
  onSelectionChange,
  partial = false,
  disabled = false,
}: BulkSelectionCheckboxProps) {
  const box = useRef<HTMLInputElement>(null);
  // "Mixed" is a property of the element, not an attribute React sets.
  useEffect(() => {
    if (box.current) box.current.indeterminate = partial && !selected;
  }, [partial, selected]);
  return (
    <input
      ref={box}
      type="checkbox"
      className="accent-primary size-4 shrink-0 cursor-pointer disabled:cursor-not-allowed disabled:opacity-40"
      checked={selected}
      disabled={disabled}
      aria-label={label}
      onClick={(event) => event.stopPropagation()}
      onChange={(event) => {
        const shiftKey = event.nativeEvent instanceof MouseEvent && event.nativeEvent.shiftKey;
        onSelectionChange(event.target.checked, shiftKey);
      }}
    />
  );
}
