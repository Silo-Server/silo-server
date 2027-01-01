import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { ChevronDown } from "lucide-react";
import { numberText, useT, type Translate } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

interface LibraryOption {
  id: number;
  name: string;
  type?: string;
}

function isLibraryEligible(library: LibraryOption, eligibleKinds?: string[]): boolean {
  if (!eligibleKinds || eligibleKinds.length === 0) return true;
  if (!library.type) return true;
  if (library.type === "mixed") return true;
  return eligibleKinds.includes(library.type);
}

function formatLibraryFilterSummary(
  t: Translate,
  libraryIds: number[],
  libraries: LibraryOption[],
  emptyLabel: string,
): string {
  if (libraryIds.length === 0) {
    return emptyLabel;
  }

  const names = libraryIds
    .map((libraryId) => libraries.find((library) => library.id === libraryId)?.name)
    .filter((name): name is string => Boolean(name));

  if (names.length === 0) {
    const count = { count: libraryIds.length, count_text: numberText(libraryIds.length) };
    // Before the list has loaded, nothing is known of them but how many.
    return libraries.length === 0
      ? t("web.profiles.libraries.count", count)
      : t("web.profiles.librarySelect.unavailable", count);
  }
  if (libraryIds.length === 1) return names[0]!;
  const fallback = t("web.profiles.librarySelect.libraryFallback");
  // Unnamed IDs (deleted or not yet loaded) still count toward "+N more".
  if (libraryIds.length === 2 && names.length === 2) {
    return t("web.profiles.librarySelect.pair", {
      first: names[0] ?? fallback,
      second: names[1] ?? fallback,
    });
  }
  const more = libraryIds.length - 1;
  return t("web.profiles.librarySelect.more", {
    count: more,
    count_text: more,
    name: names[0] ?? fallback,
  });
}

function toggleLibrarySelection(
  selectedIds: number[],
  libraryId: number,
  checked: boolean,
): number[] {
  if (checked) {
    return selectedIds.includes(libraryId) ? selectedIds : [...selectedIds, libraryId];
  }
  return selectedIds.filter((id) => id !== libraryId);
}

export default function LibraryMultiSelect({
  libraries,
  value,
  onChange,
  eligibleKinds,
  emptyLabel: emptyLabelProp,
  allOptionLabel: allOptionLabelProp,
  hideAllOption = false,
  ineligibleReason,
  triggerClassName,
  disabled,
  triggerLabel,
}: {
  libraries: LibraryOption[];
  value: number[];
  onChange: (libraryIds: number[]) => void;
  eligibleKinds?: string[];
  emptyLabel?: string;
  /** The menu's reset item, when it should read differently from the empty summary. */
  allOptionLabel?: string;
  hideAllOption?: boolean;
  ineligibleReason?: string;
  triggerClassName?: string;
  disabled?: boolean;
  /** Read before the summary by screen readers, when no visible label names the button. */
  triggerLabel?: string;
}) {
  const t = useT();
  const emptyLabel = emptyLabelProp ?? t("web.profiles.librarySelect.allLibraries");
  const allOptionLabel = allOptionLabelProp ?? emptyLabel;
  const hasIneligible =
    Array.isArray(eligibleKinds) &&
    eligibleKinds.length > 0 &&
    libraries.some((library) => !isLibraryEligible(library, eligibleKinds));
  // Picked libraries the list does not have: deleted, or hidden from this viewer. They are
  // shown so that they can be unticked, and only the viewer takes them away.
  const available = value.filter((id) => libraries.some((library) => library.id === id));
  const unavailable = libraries.length === 0 ? 0 : value.length - available.length;

  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          type="button"
          variant="outline"
          className={triggerClassName ?? "w-full justify-between"}
          disabled={disabled}
        >
          <span className="truncate">
            {triggerLabel ? (
              <span className="sr-only">
                {t("web.profiles.librarySelect.triggerLabel", { label: triggerLabel })}
              </span>
            ) : null}
            {formatLibraryFilterSummary(t, value, libraries, emptyLabel)}
          </span>
          <ChevronDown className="ms-2 h-4 w-4 shrink-0" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent className={cn("w-[260px]", TOUCH_TARGETS)} align="start">
        {hideAllOption ? null : (
          <>
            <DropdownMenuItem
              disabled={value.length === 0}
              onSelect={(event) => {
                event.preventDefault();
                onChange([]);
              }}
            >
              {allOptionLabel}
            </DropdownMenuItem>
            <DropdownMenuSeparator />
          </>
        )}
        {unavailable > 0 ? (
          <>
            <DropdownMenuCheckboxItem
              checked
              onCheckedChange={() => onChange(available)}
              onSelect={(event) => event.preventDefault()}
            >
              <span className="grid">
                {t("web.profiles.librarySelect.unavailable", {
                  count: unavailable,
                  count_text: numberText(unavailable),
                })}
                <span className="text-muted-foreground text-xs">
                  {t("web.profiles.librarySelect.unavailableHelp")}
                </span>
              </span>
            </DropdownMenuCheckboxItem>
            <DropdownMenuSeparator />
          </>
        ) : null}
        {libraries.map((library) => {
          const eligible = isLibraryEligible(library, eligibleKinds);
          const selected = value.includes(library.id);
          // Allow deselecting an already-selected ineligible library (e.g.
          // eligibility shrank after the library type changed), but block
          // selecting a new ineligible one.
          const handleCheckedChange = (checked: boolean | "indeterminate") => {
            const next = Boolean(checked);
            if (!eligible && next) return;
            onChange(toggleLibrarySelection(value, library.id, next));
          };
          return (
            <DropdownMenuCheckboxItem
              key={library.id}
              checked={selected}
              disabled={!eligible && !selected}
              onCheckedChange={handleCheckedChange}
              onSelect={(event) => event.preventDefault()}
            >
              {library.name}
            </DropdownMenuCheckboxItem>
          );
        })}
        {hasIneligible && ineligibleReason ? (
          <>
            <DropdownMenuSeparator />
            <DropdownMenuLabel className="text-muted-foreground text-xs leading-snug font-normal whitespace-normal">
              {ineligibleReason}
            </DropdownMenuLabel>
          </>
        ) : null}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
