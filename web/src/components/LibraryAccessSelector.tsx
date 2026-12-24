import type { Library } from "@/api/types";
import { libraryTypeLabel } from "@/components/admin/libraries/libraryTypes";
import { Badge } from "@/components/ui/badge";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";

interface LibraryAccessSelectorProps {
  libraries: Library[];
  value: number[] | null;
  onChange: (value: number[] | null) => void;
  // Label for the null state. Groups and invitations use the default "All
  // libraries"; the per-user policy form names where the account's default
  // scope comes from ("Inherit from group", "Admin default", ...), since null
  // there means that default applies.
  allLabel?: string;
  // Optional helper line shown while value is null (e.g. what the inherited
  // scope currently resolves to).
  emptyHint?: string;
}

function sortByLibraryOrder(libraries: Library[], ids: number[]) {
  const selected = new Set(ids);
  return libraries.filter((library) => selected.has(library.id)).map((library) => library.id);
}

export function LibraryAccessSelector({
  libraries,
  value,
  onChange,
  allLabel,
  emptyHint,
}: LibraryAccessSelectorProps) {
  const t = useT();
  const allLibraries = value === null;

  function handleAllLibrariesChange(checked: boolean) {
    onChange(checked ? null : libraries.map((library) => library.id));
  }

  function handleLibraryToggle(libraryId: number, checked: boolean) {
    const current = value ?? libraries.map((library) => library.id);
    const next = checked
      ? sortByLibraryOrder(libraries, [...current, libraryId])
      : current.filter((id) => id !== libraryId);
    onChange(next);
  }

  return (
    <div className="space-y-2">
      <div className="flex items-center justify-between">
        <Label>{t("web.profiles.libraryAccess.label")}</Label>
        <div className="flex items-center gap-2">
          <span className="text-muted-foreground text-xs">
            {allLabel ?? t("web.profiles.libraryAccess.allLibraries")}
          </span>
          <Switch
            checked={allLibraries}
            onCheckedChange={handleAllLibrariesChange}
            aria-label={allLabel ?? t("web.profiles.libraryAccess.allLibraries")}
          />
        </div>
      </div>

      {allLibraries && emptyHint && <p className="text-muted-foreground text-xs">{emptyHint}</p>}

      {!allLibraries && (
        <div className="grid gap-1.5">
          {libraries.length === 0 ? (
            <p className="text-muted-foreground text-xs">{t("web.profiles.noLibraries")}</p>
          ) : (
            libraries.map((library) => {
              const checked = value?.includes(library.id) ?? false;
              return (
                // The row labels its switch. Below `lg` it is 44px tall and a
                // tap anywhere on it flips the switch; from `lg` up only the
                // switch takes the pointer.
                <label
                  key={library.id}
                  className={cn(
                    "border-border flex items-center justify-between gap-3 rounded-md border px-3 py-1.5",
                    "max-lg:min-h-11 max-lg:cursor-pointer lg:pointer-events-none",
                  )}
                >
                  <div className="flex min-w-0 items-center gap-2">
                    <span className="text-sm">{library.name}</span>
                    {!library.enabled && (
                      <Badge variant="outline" className="px-1 py-0 text-[0.625rem]">
                        {t("web.profiles.libraryAccess.disabled")}
                      </Badge>
                    )}
                    {library.combining && (
                      <Badge variant="outline" className="px-1 py-0 text-[0.625rem]">
                        {t("web.profiles.libraryAccess.combining")}
                      </Badge>
                    )}
                    <span className="text-muted-foreground text-xs">
                      {libraryTypeLabel(library.type)}
                    </span>
                  </div>
                  <Switch
                    checked={checked}
                    onCheckedChange={(nextChecked) => handleLibraryToggle(library.id, nextChecked)}
                    className="lg:pointer-events-auto"
                  />
                </label>
              );
            })
          )}
          {libraries.some((library) => library.combining) ? (
            <p className="text-warning text-xs">{t("web.profiles.libraryAccess.combiningHelp")}</p>
          ) : null}
        </div>
      )}
    </div>
  );
}
