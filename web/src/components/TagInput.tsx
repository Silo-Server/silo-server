import {
  useContext,
  useEffect,
  useId,
  useState,
  useRef,
  type KeyboardEvent,
  type ReactNode,
  type RefObject,
} from "react";
import { Popover as PopoverPrimitive } from "radix-ui";
import { X } from "lucide-react";
import { PortalContainerContext } from "@/components/ui/portal-container-context";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";
import { isImeComposing } from "@/lib/imeComposition";

/** The bordered field that holds tag chips and the text box. */
export const TAG_FIELD_CLASS =
  "border-input bg-background focus-within:border-ring focus-within:ring-ring/50 flex min-h-9 flex-wrap items-center gap-1.5 rounded-md border px-3 py-1.5 text-sm shadow-xs transition-[color,box-shadow] focus-within:ring-[3px]";

/** A tag shown as a chip with a remove button. */
export function TagChip({ tag, onRemove }: { tag: string; onRemove: () => void }) {
  const t = useT();
  return (
    <span
      dir="auto"
      className="bg-primary/15 text-primary inline-flex items-center gap-1 rounded-md px-2 py-0.5 text-xs font-medium"
    >
      {tag}
      <button
        type="button"
        onClick={(e) => {
          e.stopPropagation();
          onRemove();
        }}
        aria-label={t("web.settings.interface.remove", { label: tag })}
        className="hover:bg-primary/20 rounded-full p-0.5 transition-colors"
      >
        <X className="size-3" />
      </button>
    </span>
  );
}

/**
 * A tag field with a list of options under it. The field keeps focus while
 * the list is open, and clicking inside the field does not close the list.
 * The list renders next to the field rather than under document.body, so a
 * dialog's scroll lock still lets it scroll; a PortalContainerContext moves it.
 * Inside a dialog it stays within the dialog: it flips and shrinks to fit there.
 */
export function TagSuggestions({
  open,
  onOpenChange,
  anchorRef,
  listboxId,
  activeId,
  listLabel,
  multiselectable,
  contentClassName,
  field,
  children,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  anchorRef: RefObject<HTMLDivElement | null>;
  listboxId: string;
  /** The highlighted option's id, kept scrolled into view. */
  activeId?: string;
  listLabel: string;
  multiselectable?: boolean;
  contentClassName: string;
  field: ReactNode;
  children: ReactNode;
}) {
  const portalContainer = useContext(PortalContainerContext);
  const [anchor, setAnchor] = useState<HTMLElement | null>(null);
  const dialog = anchor?.closest('[role="dialog"]') ?? undefined;
  // Scrolls the list alone: scrollIntoView would also scroll the dialog,
  // and before the list is placed it sits above it.
  useEffect(() => {
    const list = open && activeId ? document.getElementById(listboxId) : null;
    const option = activeId ? document.getElementById(activeId) : null;
    if (!list || !option) return;
    const listRect = list.getBoundingClientRect();
    const optionRect = option.getBoundingClientRect();
    if (optionRect.top < listRect.top) list.scrollTop -= listRect.top - optionRect.top;
    else if (optionRect.bottom > listRect.bottom)
      list.scrollTop += optionRect.bottom - listRect.bottom;
  }, [open, activeId, listboxId]);
  const content = (
    <PopoverPrimitive.Content
      // The listbox carries the popup's semantics, not a dialog.
      role="presentation"
      align="start"
      sideOffset={4}
      collisionPadding={8}
      collisionBoundary={dialog}
      onOpenAutoFocus={(e) => e.preventDefault()}
      onCloseAutoFocus={(e) => e.preventDefault()}
      onInteractOutside={(e) => {
        if (e.target instanceof Node && anchorRef.current?.contains(e.target)) {
          e.preventDefault();
        }
      }}
      className={cn(
        "border-border bg-popover text-popover-foreground z-50 rounded-md border shadow-md",
        contentClassName,
      )}
    >
      <div
        id={listboxId}
        role="listbox"
        aria-label={listLabel}
        aria-multiselectable={multiselectable || undefined}
        className="max-h-[min(16rem,var(--radix-popover-content-available-height))] overflow-y-auto overscroll-contain p-1"
      >
        {children}
      </div>
    </PopoverPrimitive.Content>
  );
  return (
    <PopoverPrimitive.Root open={open} onOpenChange={onOpenChange}>
      <PopoverPrimitive.Anchor asChild ref={setAnchor}>
        {field}
      </PopoverPrimitive.Anchor>
      {portalContainer ? (
        <PopoverPrimitive.Portal container={portalContainer}>{content}</PopoverPrimitive.Portal>
      ) : (
        content
      )}
    </PopoverPrimitive.Root>
  );
}

/** One option row of TagSuggestions; picking it keeps focus in the field. */
export function TagOption({
  id,
  selected,
  active,
  label,
  onHover,
  onPick,
  children,
}: {
  id: string;
  selected: boolean;
  active: boolean;
  label?: string;
  onHover: () => void;
  onPick: () => void;
  children: ReactNode;
}) {
  return (
    <div
      id={id}
      role="option"
      aria-selected={selected}
      aria-label={label}
      className={cn(
        "flex cursor-pointer items-center gap-2 rounded-sm px-2 py-1.5 text-sm select-none",
        active && "bg-accent text-accent-foreground",
      )}
      // Keep focus in the field so its blur does not add the typed text.
      onMouseDown={(e) => e.preventDefault()}
      onMouseMove={onHover}
      onClick={onPick}
    >
      {children}
    </div>
  );
}

function normalizeTag(tag: string) {
  return tag.trim().replace(/\s+/gu, " ");
}

function tagKey(tag: string) {
  return normalizeTag(tag).toLowerCase();
}

interface TagInputProps {
  id?: string;
  value: string[];
  onChange: (tags: string[]) => void;
  placeholder?: string;
  className?: string;
  /** When suggestions are present, match typed entries and suggestions ignoring case and extra spaces. */
  suggestions?: string[];
  /** The accessible name of the suggestion list. */
  suggestionsLabel?: string;
}

export function TagInput({
  id,
  value,
  onChange,
  placeholder,
  className,
  suggestions,
  suggestionsLabel,
}: TagInputProps) {
  const t = useT();
  const [input, setInput] = useState("");
  const [open, setOpen] = useState(false);
  // -1: no suggestion highlighted, so Enter adds the typed text.
  const [active, setActive] = useState(-1);
  const inputRef = useRef<HTMLInputElement>(null);
  const anchorRef = useRef<HTMLDivElement>(null);
  const listboxId = useId();

  const taken = new Set(value.map(tagKey));
  const query = tagKey(input);
  const offered = (suggestions ?? []).filter((suggestion) => {
    const key = tagKey(suggestion);
    return !taken.has(key) && key.includes(query);
  });
  const showList = open && offered.length > 0;
  const index = active < offered.length ? active : -1;

  function addTag(tag: string) {
    const trimmed = suggestions ? normalizeTag(tag) : tag.trim();
    const duplicate = suggestions ? taken.has(tagKey(trimmed)) : value.includes(trimmed);
    if (trimmed && !duplicate) {
      onChange([...value, trimmed]);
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
      ref={anchorRef}
      className={cn(TAG_FIELD_CLASS, className)}
      onClick={() => inputRef.current?.focus()}
    >
      {value.map((tag, i) => (
        <TagChip key={`${tag}-${i}`} tag={tag} onRemove={() => removeTag(i)} />
      ))}
      <input
        id={id}
        ref={inputRef}
        type="text"
        value={input}
        {...(suggestions
          ? {
              role: "combobox",
              "aria-expanded": showList,
              "aria-controls": showList ? listboxId : undefined,
              "aria-autocomplete": "list" as const,
              "aria-activedescendant": showList && index >= 0 ? `${listboxId}-${index}` : undefined,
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
        placeholder={
          value.length === 0 ? (placeholder ?? t("web.common.ui.tagInput.placeholder")) : ""
        }
        className="text-foreground placeholder:text-muted-foreground/50 min-w-[80px] flex-1 border-0 bg-transparent text-sm outline-none"
      />
    </div>
  );

  if (!suggestions) return field;

  return (
    <TagSuggestions
      open={showList}
      onOpenChange={setOpen}
      anchorRef={anchorRef}
      listboxId={listboxId}
      activeId={showList && index >= 0 ? `${listboxId}-${index}` : undefined}
      listLabel={suggestionsLabel ?? placeholder ?? t("web.common.ui.tagInput.placeholder")}
      contentClassName="w-[var(--radix-popover-trigger-width)]"
      field={field}
    >
      {offered.map((option, i) => (
        <TagOption
          key={option}
          id={`${listboxId}-${i}`}
          selected={i === index}
          active={i === index}
          onHover={() => setActive(i)}
          onPick={() => addTag(option)}
        >
          <span dir="auto" className="min-w-0 flex-1 truncate">
            {option}
          </span>
        </TagOption>
      ))}
    </TagSuggestions>
  );
}
