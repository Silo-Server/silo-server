import { useEffect, useMemo, useRef, useState, type RefObject } from "react";
import { Search } from "lucide-react";
import { VisuallyHidden } from "radix-ui";
import { useNavigate } from "react-router";

import { useAppLanguage, useT } from "@/i18n";

import { Dialog, DialogContent, DialogDescription, DialogTitle } from "@/components/ui/dialog";
import { SettingsLocation } from "@/components/settings/SettingsLocation";
import { countSettingsSearchItems } from "@/components/settings/settingsSearch";
import { useSettingsSearch } from "@/hooks/useSettingsSearch";
import { useUserSettingsGroups } from "@/hooks/useUserSettingsGroups";
import { navigateToPluginRoute } from "@/lib/buildPluginHref";
import type { AdminNavGroup, AdminNavItem } from "@/lib/adminNavigation";
import { revealSettingState } from "@/lib/settingReveal";
import type { SettingsSearchResult } from "@/lib/settingsSearch/search";
import { cn } from "@/lib/utils";
import { isImeComposing } from "@/lib/imeComposition";

type PaletteResult = SettingsSearchResult<AdminNavItem>;

const LISTBOX_ID = "admin-command-results";

/** The key that closes the dialog, as printed on the keyboard. */
const ESCAPE_KEY_LABEL = "ESC";

interface AdminSectionCommandDialogProps {
  sections: readonly AdminNavGroup[];
  open: boolean;
  onOpenChange: (open: boolean) => void;
}

/**
 * The admin area's search. Empty, it lists every admin page. A query finds
 * pages and settings by name or by plain question, with the person's own
 * settings after the server's, and a picked setting is shown on its page.
 */
export function AdminSectionCommandDialog({
  sections,
  open,
  onOpenChange,
}: AdminSectionCommandDialogProps) {
  const t = useT();
  const inputRef = useRef<HTMLInputElement>(null);
  // Set while a picked result closes the dialog: focus then goes to the page
  // it opens, not back to the search button.
  const picked = useRef(false);

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.defaultPrevented || !(event.metaKey || event.ctrlKey)) return;
      if (event.key.toLowerCase() !== "k") return;

      event.preventDefault();
      event.stopPropagation();
      event.stopImmediatePropagation();
      onOpenChange(true);
      // Already open: select what is typed, ready to replace.
      inputRef.current?.focus();
      inputRef.current?.select();
    };

    window.addEventListener("keydown", onKeyDown, { capture: true });
    return () => window.removeEventListener("keydown", onKeyDown, { capture: true });
  }, [onOpenChange]);

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        className="top-[18%] flex max-h-[min(34rem,calc(82dvh-1rem))] translate-y-0 flex-col gap-0 overflow-hidden p-0 sm:max-w-xl"
        showCloseButton={false}
        onCloseAutoFocus={(event) => {
          if (picked.current) event.preventDefault();
          picked.current = false;
        }}
      >
        <VisuallyHidden.Root>
          <DialogTitle>{t("web.admin.homeRows.commandDialog.title")}</DialogTitle>
          <DialogDescription>{t("web.admin.homeRows.commandDialog.description")}</DialogDescription>
        </VisuallyHidden.Root>
        <AdminCommandPalette
          sections={sections}
          inputRef={inputRef}
          onPick={() => {
            picked.current = true;
            onOpenChange(false);
          }}
        />
      </DialogContent>
    </Dialog>
  );
}

/** Mounted while the dialog is open, so each opening starts with an empty query. */
function AdminCommandPalette({
  sections,
  inputRef,
  onPick,
}: {
  sections: readonly AdminNavGroup[];
  inputRef: RefObject<HTMLInputElement | null>;
  onPick: () => void;
}) {
  const t = useT();
  const navigate = useNavigate();
  const language = useAppLanguage();
  const scrollerRef = useRef<HTMLDivElement>(null);
  const [query, setQuery] = useState("");
  const [selectedIndex, setSelectedIndex] = useState(0);

  const personalGroups = useUserSettingsGroups();
  const searchable = useMemo(
    () => [
      ...sections,
      ...personalGroups.map((group): AdminNavGroup => ({ ...group, secondary: true })),
    ],
    [sections, personalGroups],
  );
  const matches = useSettingsSearch(searchable, query, true);
  const results: PaletteResult[] = useMemo(
    () => matches ?? sections.flatMap((group) => group.items.map((item) => ({ group, item }))),
    // eslint-disable-next-line react-hooks/exhaustive-deps -- labels are resolved while listing
    [matches, sections, language],
  );
  const selected = results[Math.min(selectedIndex, results.length - 1)];

  function pick({ item, setting }: PaletteResult) {
    onPick();
    if (item.external) {
      void navigateToPluginRoute(item.href);
      return;
    }
    navigate(item.href, { state: revealSettingState(item, setting) });
  }

  function select(index: number) {
    const next = (index + results.length) % results.length;
    setSelectedIndex(next);
    document.getElementById(resultId(results[next]!))?.scrollIntoView?.({ block: "nearest" });
  }

  function handleInputKeyDown(event: React.KeyboardEvent<HTMLInputElement>) {
    if (isImeComposing(event) || !selected) return;
    const current = results.indexOf(selected);
    if (event.key === "ArrowDown") {
      event.preventDefault();
      select(current + 1);
    } else if (event.key === "ArrowUp") {
      event.preventDefault();
      select(current - 1);
    } else if (event.key === "Enter") {
      event.preventDefault();
      pick(selected);
    }
  }

  const row = (result: PaletteResult, located: boolean) => (
    <PaletteResultRow
      key={resultId(result)}
      result={result}
      located={located}
      selected={result === selected}
      onMouseEnter={() => setSelectedIndex(results.indexOf(result))}
      onPick={() => pick(result)}
    />
  );

  return (
    <>
      <div className="border-border flex h-12 shrink-0 items-center border-b px-4">
        <Search className="text-muted-foreground me-3 h-4 w-4 shrink-0" aria-hidden="true" />
        <input
          ref={inputRef}
          type="search"
          role="combobox"
          aria-expanded={results.length > 0}
          aria-controls={LISTBOX_ID}
          aria-autocomplete="list"
          value={query}
          onChange={(event) => {
            setQuery(event.target.value);
            setSelectedIndex(0);
            // The best result is the first one, so show the list from the top.
            if (scrollerRef.current) scrollerRef.current.scrollTop = 0;
          }}
          onKeyDown={handleInputKeyDown}
          placeholder={t("web.admin.homeRows.commandDialog.searchPlaceholder")}
          aria-label={t("web.admin.homeRows.commandDialog.searchLabel")}
          aria-activedescendant={selected ? resultId(selected) : undefined}
          className="placeholder:text-muted-foreground h-full min-w-0 flex-1 bg-transparent text-sm outline-none"
          autoComplete="off"
          autoFocus
        />
        <kbd className="bg-muted text-muted-foreground pointer-events-none ms-3 hidden rounded border px-1.5 py-0.5 text-[0.625rem] font-medium select-none sm:inline-flex">
          {ESCAPE_KEY_LABEL}
        </kbd>
      </div>

      <div
        ref={scrollerRef}
        className="overlay-scroll min-h-0 flex-1 overflow-y-auto overscroll-contain p-2"
      >
        <div
          id={LISTBOX_ID}
          role="listbox"
          aria-label={t("web.admin.homeRows.commandDialog.resultsLabel")}
          className={matches ? "space-y-1" : "space-y-3"}
        >
          {matches
            ? matches.map((result) => row(result, true))
            : sections.map((group, index) => (
                <div key={group.label} role="group" aria-labelledby={`${LISTBOX_ID}-${index}`}>
                  <div
                    id={`${LISTBOX_ID}-${index}`}
                    className="text-muted-foreground px-2 pb-1 text-xs font-medium"
                  >
                    {group.label}
                  </div>
                  <div className="space-y-1">
                    {results
                      .filter((result) => result.group === group)
                      .map((result) => row(result, false))}
                  </div>
                </div>
              ))}
        </div>
        {results.length === 0 ? (
          <p className="text-muted-foreground px-3 py-6 text-center text-sm">
            {t("web.admin.homeRows.commandDialog.noMatches")}
          </p>
        ) : null}
      </div>

      <div
        role="status"
        className="text-muted-foreground border-border shrink-0 border-t px-4 py-2 text-xs"
      >
        {matches
          ? t("web.admin.homeRows.commandDialog.matchCount", { count: matches.length })
          : t("web.admin.homeRows.commandDialog.sectionCount", {
              count: countSettingsSearchItems(sections),
            })}
      </div>
    </>
  );
}

function PaletteResultRow({
  result,
  located,
  selected,
  onMouseEnter,
  onPick,
}: {
  result: PaletteResult;
  /** Say where the result is. The list of all pages has headings for that. */
  located: boolean;
  selected: boolean;
  onMouseEnter: () => void;
  onPick: () => void;
}) {
  const t = useT();
  const { group, item, setting } = result;
  const Icon = item.icon;
  const location = [
    group.secondary ? t("web.admin.homeRows.commandDialog.personalSettings") : group.label,
    item.label,
  ];

  return (
    <button
      id={resultId(result)}
      type="button"
      role="option"
      tabIndex={-1}
      aria-selected={selected}
      onMouseMove={onMouseEnter}
      onClick={onPick}
      className={cn(
        "flex w-full items-start gap-3 rounded-md px-3 py-2 text-start transition-colors",
        selected ? "bg-accent text-accent-foreground" : "hover:bg-accent/70",
      )}
    >
      <span className="text-muted-foreground mt-0.5 flex h-5 w-5 shrink-0 items-center justify-center">
        <Icon className="h-4 w-4" aria-hidden="true" />
      </span>
      <span className="min-w-0">
        <span className="text-foreground block text-sm font-medium">
          {setting ? setting.label : located ? <SettingsLocation parts={location} /> : item.label}
        </span>
        {setting ? (
          <span className="text-muted-foreground mt-0.5 block text-xs">
            <SettingsLocation parts={location} />
          </span>
        ) : null}
        {item.description && !setting ? (
          <span className="text-muted-foreground mt-0.5 block text-xs leading-relaxed">
            {item.description}
          </span>
        ) : null}
      </span>
    </button>
  );
}

function resultId({ item, setting }: PaletteResult) {
  return `admin-command-${`${item.href} ${setting?.id ?? ""}`.replace(/[^a-z0-9]+/gi, "-")}`;
}
