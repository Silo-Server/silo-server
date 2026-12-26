import { useEffect, useId, useRef, useState, type KeyboardEvent } from "react";
import { Check, ChevronsUpDown } from "lucide-react";

import { Button } from "@/components/ui/button";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { useT } from "@/i18n";
import { isImeComposing } from "@/lib/imeComposition";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import type { PickerOption, PickerPage } from "./pickerPage";

/**
 * A required pick of one option: a labelled combobox whose list is searched
 * and read a page at a time. The caller holds the search text (and debounces
 * it before reading) and hands back the page it read; the picker draws it,
 * with its loading, empty, failed and "more" states. There is no "any"
 * entry: a picker that has a value always names one.
 */
export function AccessPicker({
  label,
  placeholder,
  value,
  onChange,
  search,
  onSearchChange,
  page,
  disabled = false,
  className,
  onOpenChange,
}: {
  label: string;
  placeholder: string;
  value: PickerOption | null;
  onChange: (option: PickerOption) => void;
  search: string;
  onSearchChange: (search: string) => void;
  page: PickerPage;
  disabled?: boolean;
  className?: string;
  /** Told when the list opens or closes: a list read from the server is read only while open. */
  onOpenChange?: (open: boolean) => void;
}) {
  const t = useT();
  const labelId = useId();
  const listId = useId();
  const [open, setOpen] = useState(false);
  const [chosen, setActive] = useState(-1);
  // A failed refresh can leave cached choices behind the error. Keyboard
  // navigation and aria-activedescendant follow only the visible options.
  const options = page.isLoading || page.isError ? [] : page.options;
  const active = chosen < options.length ? chosen : -1;
  const list = useRef<HTMLDivElement>(null);
  const optionId = (index: number) => `${listId}-option-${index}`;

  useEffect(() => {
    if (active < 0) return;
    // Keyboard moves keep the active option in view.
    document.getElementById(`${listId}-option-${active}`)?.scrollIntoView?.({ block: "nearest" });
  }, [active, listId]);

  function pick(option: PickerOption) {
    onChange(option);
    setOpen(false);
    onOpenChange?.(false);
    onSearchChange("");
  }

  function onKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (isImeComposing(event)) return;
    const count = options.length;
    // With no option to point at, the arrows point at none.
    if (count === 0 && (event.key === "ArrowDown" || event.key === "ArrowUp")) {
      event.preventDefault();
      setActive(-1);
    } else if (event.key === "ArrowDown") {
      event.preventDefault();
      // An index the options outgrew counts as none: down starts at the top.
      setActive((i) => Math.min((i < count ? i : -1) + 1, count - 1));
    } else if (event.key === "ArrowUp") {
      event.preventDefault();
      setActive((i) => Math.max((i < count ? i : count) - 1, 0));
    } else if (event.key === "Enter") {
      event.preventDefault();
      const option = options[active];
      if (option) pick(option);
    }
  }

  return (
    <div className={cn("w-56 max-w-full space-y-1", className)}>
      <span id={labelId} className="block text-xs font-medium">
        {label}
      </span>
      <Popover
        open={open}
        onOpenChange={(next) => {
          setOpen(next);
          onOpenChange?.(next);
          setActive(-1);
          if (!next) onSearchChange("");
        }}
      >
        <PopoverTrigger asChild disabled={disabled}>
          <button
            type="button"
            role="combobox"
            data-slot="select-trigger"
            aria-labelledby={labelId}
            aria-expanded={open}
            aria-controls={listId}
            className={cn(
              "border-input bg-background focus-visible:ring-ring flex h-9 w-full items-center justify-between gap-2 rounded-md border px-3 text-start text-sm shadow-xs focus-visible:ring-1 focus-visible:outline-none disabled:cursor-not-allowed disabled:opacity-50",
              !value && "text-muted-foreground",
            )}
          >
            <span dir="auto" className="min-w-0 truncate">
              {value ? value.label : placeholder}
            </span>
            <ChevronsUpDown className="size-4 shrink-0 opacity-50" aria-hidden="true" />
          </button>
        </PopoverTrigger>
        <PopoverContent
          align="start"
          className={cn("w-[min(22rem,calc(100vw-2rem))] p-0", TOUCH_TARGETS)}
          onOpenAutoFocus={(event) => event.preventDefault()}
        >
          <div className="border-b p-2">
            <input
              data-slot="input"
              value={search}
              onChange={(event) => {
                onSearchChange(event.target.value);
                setActive(-1);
              }}
              onKeyDown={onKeyDown}
              placeholder={t("web.admin.tv.access.picker.search")}
              aria-label={t("web.admin.tv.access.picker.searchLabel", { label })}
              role="combobox"
              aria-expanded
              aria-autocomplete="list"
              aria-controls={listId}
              aria-activedescendant={active >= 0 ? optionId(active) : undefined}
              className="border-input bg-background placeholder:text-muted-foreground flex h-9 w-full rounded-md border px-2 text-sm outline-none"
              autoFocus
            />
          </div>
          <div
            id={listId}
            ref={list}
            role="listbox"
            aria-labelledby={labelId}
            className="max-h-72 overflow-y-auto overscroll-contain p-1"
          >
            {page.isLoading ? (
              <p className="text-muted-foreground py-3 text-center text-sm">
                {t("web.admin.tv.access.picker.loading")}
              </p>
            ) : page.isError ? (
              <div role="alert" className="space-y-2 p-2 text-sm">
                <p>{t("web.admin.tv.access.picker.loadFailed")}</p>
                <Button type="button" size="sm" variant="outline" onClick={page.retry}>
                  {t("common.tryAgain")}
                </Button>
              </div>
            ) : options.length === 0 ? (
              <p className="text-muted-foreground py-3 text-center text-sm">
                {t("web.admin.tv.access.picker.none")}
              </p>
            ) : (
              options.map((option, index) => (
                <button
                  key={option.id}
                  id={optionId(index)}
                  type="button"
                  role="option"
                  data-slot="select-item"
                  aria-selected={value?.id === option.id}
                  className={cn(
                    "hover:bg-accent hover:text-accent-foreground flex w-full items-start gap-2 rounded-sm px-2 py-1.5 text-start text-sm",
                    active === index && "bg-accent text-accent-foreground",
                  )}
                  onClick={() => pick(option)}
                >
                  <Check
                    className={cn(
                      "mt-0.5 size-4 shrink-0",
                      value?.id === option.id ? "opacity-100" : "opacity-0",
                    )}
                    aria-hidden="true"
                  />
                  <span className="min-w-0 flex-1">
                    <span dir="auto" className="block wrap-anywhere">
                      {option.label}
                    </span>
                    {option.detail ? (
                      <span
                        dir="auto"
                        className="text-muted-foreground block text-xs wrap-anywhere"
                      >
                        {option.detail}
                      </span>
                    ) : null}
                  </span>
                </button>
              ))
            )}
          </div>
          {page.isMoreError ? (
            <p role="alert" className="text-destructive px-3 pb-1 text-xs">
              {t("web.admin.tv.access.picker.moreFailed")}
            </p>
          ) : null}
          {page.hasMore || page.isMoreError ? (
            <div className="border-t p-1">
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="w-full"
                disabled={page.isLoadingMore}
                onClick={page.loadMore}
              >
                {page.isMoreError ? t("common.tryAgain") : t("web.admin.tv.access.picker.more")}
              </Button>
            </div>
          ) : null}
        </PopoverContent>
      </Popover>
    </div>
  );
}
