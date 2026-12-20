import { useEffect, useId, useState, useRef, type KeyboardEvent } from "react";
import { Popover as PopoverPrimitive } from "radix-ui";
import { X } from "lucide-react";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";
import { isImeComposing } from "@/lib/imeComposition";

const trim = (tag: string) => tag.trim();

interface TagInputProps {
  id?: string;
  /** Names the field when no label does, and names its suggestion list. */
  "aria-label"?: string;
  value: string[];
  onChange: (tags: string[]) => void;
  placeholder?: string;
  className?: string;
  /** Puts a typed or picked tag in the form it is kept in. Trims by default. */
  normalize?: (tag: string) => string;
  /** Tags listed under the field: those not added yet that contain the normalized text. */
  suggestions?: string[];
}

/**
 * Tags as removable chips and a text box that adds one on Enter, comma or
 * blur. With suggestions it is a combobox whose list opens under the field;
 * the field keeps focus while the list is open. The list renders next to the
 * field rather than under document.body, so a dialog's scroll lock still lets
 * it scroll, and inside a dialog it flips and shrinks to stay within it.
 */
export function TagInput({
  id,
  "aria-label": ariaLabel,
  value,
  onChange,
  placeholder,
  className,
  normalize = trim,
  suggestions,
}: TagInputProps) {
  const t = useT();
  const [input, setInput] = useState("");
  const [open, setOpen] = useState(false);
  // -1: no suggestion highlighted, so Enter adds the typed text.
  const [active, setActive] = useState(-1);
  const [anchor, setAnchor] = useState<HTMLElement | null>(null);
  const inputRef = useRef<HTMLInputElement>(null);
  const listboxId = useId();
  const shownPlaceholder = placeholder ?? t("web.common.ui.tagInput.placeholder");

  const query = normalize(input);
  const offered = (suggestions ?? []).filter((tag) => !value.includes(tag) && tag.includes(query));
  const showList = open && offered.length > 0;
  const index = active < offered.length ? active : -1;
  const activeId = showList && index >= 0 ? `${listboxId}-${index}` : undefined;

  // Scrolls the list alone: scrollIntoView would also scroll the dialog,
  // and before the list is placed it sits above it.
  useEffect(() => {
    const list = activeId ? document.getElementById(listboxId) : null;
    const option = activeId ? document.getElementById(activeId) : null;
    if (!list || !option) return;
    const listRect = list.getBoundingClientRect();
    const optionRect = option.getBoundingClientRect();
    if (optionRect.top < listRect.top) list.scrollTop -= listRect.top - optionRect.top;
    else if (optionRect.bottom > listRect.bottom)
      list.scrollTop += optionRect.bottom - listRect.bottom;
  }, [activeId, listboxId]);

  function addTag(tag: string) {
    const normalized = normalize(tag);
    if (normalized && !value.includes(normalized)) {
      onChange([...value, normalized]);
    }
    setInput("");
    setActive(-1);
  }

  function removeTag(index: number) {
    onChange(value.filter((_, i) => i !== index));
  }

  function handleKeyDown(e: KeyboardEvent<HTMLInputElement>) {
    if (isImeComposing(e)) return;
    if (e.key === "ArrowDown" && offered.length > 0) {
      e.preventDefault();
      setOpen(true);
      setActive(Math.min(index + 1, offered.length - 1));
    } else if (e.key === "ArrowUp" && showList) {
      e.preventDefault();
      setActive(Math.max(index - 1, -1));
    } else if (e.key === "Enter" && showList && index >= 0) {
      e.preventDefault();
      addTag(offered[index]!);
    } else if ((e.key === "Enter" || e.key === ",") && input.trim()) {
      e.preventDefault();
      addTag(input);
    } else if (e.key === "Escape" && showList) {
      e.preventDefault();
      e.stopPropagation();
      setOpen(false);
    } else if (e.key === "Backspace" && !input && value.length > 0) {
      removeTag(value.length - 1);
    }
  }

  const field = (
    <div
      className={cn(
        "border-input bg-background focus-within:border-ring focus-within:ring-ring/50 flex min-h-9 flex-wrap items-center gap-1.5 rounded-md border px-3 py-1.5 text-sm shadow-xs transition-[color,box-shadow] focus-within:ring-[3px]",
        className,
      )}
      onClick={() => inputRef.current?.focus()}
    >
      {value.map((tag, i) => (
        <span
          key={`${tag}-${i}`}
          dir="auto"
          className="bg-primary/15 text-primary inline-flex items-center gap-1 rounded-md px-2 py-0.5 text-xs font-medium"
        >
          {tag}
          <button
            type="button"
            onClick={(e) => {
              e.stopPropagation();
              removeTag(i);
            }}
            aria-label={t("web.settings.interface.remove", { label: tag })}
            className="hover:bg-primary/20 rounded-full p-0.5 transition-colors"
          >
            <X className="size-3" />
          </button>
        </span>
      ))}
      <input
        id={id}
        ref={inputRef}
        type="text"
        aria-label={ariaLabel}
        value={input}
        {...(suggestions
          ? {
              role: "combobox",
              "aria-expanded": showList,
              "aria-controls": showList ? listboxId : undefined,
              "aria-autocomplete": "list" as const,
              "aria-activedescendant": activeId,
            }
          : {})}
        onFocus={() => {
          setActive(-1);
          setOpen(true);
        }}
        onClick={() => {
          if (!showList) setActive(-1);
          setOpen(true);
        }}
        onChange={(e) => {
          setInput(e.target.value);
          setActive(-1);
          setOpen(true);
        }}
        onKeyDown={handleKeyDown}
        onBlur={() => {
          setOpen(false);
          if (input.trim()) addTag(input);
        }}
        placeholder={value.length === 0 ? shownPlaceholder : ""}
        className="text-foreground placeholder:text-muted-foreground/50 min-w-[80px] flex-1 border-0 bg-transparent text-sm outline-none"
      />
    </div>
  );

  if (!suggestions) return field;

  return (
    <PopoverPrimitive.Root open={showList} onOpenChange={setOpen}>
      <PopoverPrimitive.Anchor asChild ref={setAnchor}>
        {field}
      </PopoverPrimitive.Anchor>
      <PopoverPrimitive.Content
        // The listbox carries the popup's semantics, not a dialog.
        role="presentation"
        align="start"
        sideOffset={4}
        collisionPadding={8}
        collisionBoundary={anchor?.closest('[role="dialog"]') ?? undefined}
        onOpenAutoFocus={(e) => e.preventDefault()}
        onCloseAutoFocus={(e) => e.preventDefault()}
        onInteractOutside={(e) => {
          if (e.target instanceof Node && anchor?.contains(e.target)) e.preventDefault();
        }}
        className="border-border bg-popover text-popover-foreground z-50 w-[var(--radix-popover-trigger-width)] rounded-md border shadow-md"
      >
        <div
          id={listboxId}
          role="listbox"
          aria-label={ariaLabel ?? shownPlaceholder}
          className="max-h-[min(16rem,var(--radix-popover-content-available-height))] overflow-y-auto overscroll-contain p-1"
        >
          {offered.map((tag, i) => (
            <div
              key={tag}
              id={`${listboxId}-${i}`}
              role="option"
              aria-selected={i === index}
              className={cn(
                "cursor-pointer truncate rounded-sm px-2 py-1.5 text-sm select-none",
                i === index && "bg-accent text-accent-foreground",
              )}
              dir="auto"
              // Keep focus in the field so its blur does not add the typed text.
              onMouseDown={(e) => e.preventDefault()}
              onMouseMove={() => setActive(i)}
              onClick={() => addTag(tag)}
            >
              {tag}
            </div>
          ))}
        </div>
      </PopoverPrimitive.Content>
    </PopoverPrimitive.Root>
  );
}
