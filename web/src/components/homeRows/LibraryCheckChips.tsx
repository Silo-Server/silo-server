import { Checkbox } from "@/components/ui/checkbox";
import type { ChoiceLibrary } from "@/lib/homeRows/libraryChoice";
import { cn } from "@/lib/utils";

/** One checkbox chip per library. A long name wraps inside its chip. */
export function LibraryCheckChips({
  label,
  describedBy,
  libraries,
  selectedIds,
  onToggle,
  leavesOut = false,
  lockedIds,
  lockedNote,
  disabled = false,
  className,
}: {
  /** The group's accessible name. */
  label: string;
  describedBy?: string;
  libraries: readonly ChoiceLibrary[];
  selectedIds: readonly number[];
  onToggle: (id: number, on: boolean) => void;
  /** Ticked means left out, so the ticked names are struck through. */
  leavesOut?: boolean;
  /** Libraries that can't be ticked here, with `lockedNote` saying why. */
  lockedIds?: readonly number[];
  lockedNote?: string;
  disabled?: boolean;
  className?: string;
}) {
  return (
    <div
      role="group"
      aria-label={label}
      aria-describedby={describedBy}
      className={cn("flex flex-wrap gap-2", className)}
    >
      {libraries.map((library) => {
        const locked = lockedIds?.includes(library.id) ?? false;
        const checked = !locked && selectedIds.includes(library.id);
        return (
          <label
            key={library.id}
            className={cn(
              "border-border has-focus-visible:ring-ring/50 inline-flex min-h-11 max-w-full items-center gap-2.5 rounded-xl border px-3.5 py-2 text-sm font-semibold transition-colors has-focus-visible:ring-[3px]",
              checked && "bg-accent border-foreground/70",
              locked && "text-muted-foreground border-dashed",
              locked || disabled ? "cursor-not-allowed" : "hover:bg-accent/60 cursor-pointer",
            )}
          >
            <Checkbox
              checked={checked}
              disabled={locked || disabled}
              className="size-[18px] rounded-[5px] focus-visible:ring-0"
              onCheckedChange={(next) => onToggle(library.id, next === true)}
            />
            <span className="min-w-0 break-words">
              <bdi
                className={cn(checked && leavesOut && "decoration-muted-foreground line-through")}
              >
                {library.name}
              </bdi>
              {locked && lockedNote ? (
                <>
                  {" "}
                  <span className="ms-1 text-xs font-normal">{lockedNote}</span>
                </>
              ) : null}
            </span>
          </label>
        );
      })}
    </div>
  );
}
