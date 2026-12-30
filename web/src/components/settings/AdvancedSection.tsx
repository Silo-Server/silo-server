import { useLayoutEffect, useRef, useState, useSyncExternalStore, type ReactNode } from "react";
import { flushSync } from "react-dom";
import { ChevronRight } from "lucide-react";

import { numberText, useT } from "@/i18n";
import {
  isSearchingForSetting,
  SETTING_REVEALED_EVENT,
  subscribeSettingReveal,
} from "@/lib/settingReveal";
import { cn } from "@/lib/utils";
import "@/styles/admin-settings.css";

const STORAGE_PREFIX = "silo.admin.advanced.";

function storageKey(id: string) {
  return `${STORAGE_PREFIX}${id}`;
}

function readPersisted(id: string): boolean | null {
  try {
    const raw = localStorage.getItem(storageKey(id));
    if (raw === "true") return true;
    if (raw === "false") return false;
    return null;
  } catch {
    return null;
  }
}

function writePersisted(id: string, open: boolean): void {
  try {
    localStorage.setItem(storageKey(id), open ? "true" : "false");
  } catch {
    // Storage full or unavailable: the disclosure still works this session.
  }
}

export interface AdvancedSectionProps {
  /** Stable id for the persisted open state, e.g. `playback.transcoding`. */
  id: string;
  /** Number of settings inside, rendered as a muted count on the right. */
  count?: number;
  title?: string;
  /** Open state used when nothing is persisted yet. */
  defaultOpen?: boolean;
  /**
   * Forces the section open regardless of the persisted state — pass the
   * section's dirty/invalid/search-match state so a hidden field can never be
   * the reason a save bar refuses to save.
   */
  forceOpen?: boolean;
  children: ReactNode;
}

/**
 * The single disclosure primitive for advanced admin settings: an inline row at
 * the end of a group rather than a nested card. Collapsed by default, remembers
 * the admin's choice per section in localStorage, and auto-expands while
 * `forceOpen` is set. It also opens while search looks for a setting to show,
 * and stays open for this visit when the setting is inside.
 */
export function AdvancedSection({
  id,
  count,
  title: titleProp,
  defaultOpen = false,
  forceOpen = false,
  children,
}: AdvancedSectionProps) {
  const t = useT();
  const title = titleProp ?? t("web.settings.advancedSection.title");
  // Persisted choice, read once: a section's id is fixed for the life of the
  // instance (give the component a `key` if a caller ever swaps ids).
  const [persistedOpen, setPersistedOpen] = useState(() => readPersisted(id) ?? defaultOpen);
  // Explicit toggle this session, which also wins over `forceOpen` so an
  // auto-expanded section can still be collapsed.
  const [override, setOverride] = useState<boolean | null>(null);
  const [wasForcedOpen, setWasForcedOpen] = useState(forceOpen);

  // A manual collapse only outranks the *current* reason to force the section
  // open. When a new one arrives (a field inside just went dirty or invalid, or
  // a search started matching), drop the override so the save bar can never
  // block on a field the admin cannot see. Adjusting state during render is
  // cheaper than an effect: React re-renders before committing.
  if (forceOpen !== wasForcedOpen) {
    setWasForcedOpen(forceOpen);
    if (forceOpen) setOverride(null);
  }

  const searching = useSyncExternalStore(subscribeSettingReveal, isSearchingForSetting);
  const open = searching || (override ?? (persistedOpen || forceOpen));

  const contentRef = useRef<HTMLDivElement>(null);
  // A layout effect: a page that opens during the search finds the row as soon
  // as it is in the document, before passive effects run.
  useLayoutEffect(() => {
    const content = contentRef.current;
    if (!open || !content) return;
    // Written at once: the search ends right after this event, and the section
    // would close and drop the row it just found.
    const keepOpen = () => {
      if (isSearchingForSetting()) flushSync(() => setOverride(true));
    };
    content.addEventListener(SETTING_REVEALED_EVENT, keepOpen);
    return () => content.removeEventListener(SETTING_REVEALED_EVENT, keepOpen);
  }, [open]);

  function toggle() {
    const next = !open;
    setOverride(next);
    setPersistedOpen(next);
    writePersisted(id, next);
  }

  // The number reads as a bare count on screen; the accessible name spells out
  // what it counts, since it is visually pushed to the right of the row.
  const accessibleLabel =
    typeof count === "number"
      ? t("web.settings.advancedSection.accessibleLabel", {
          title,
          count,
          count_text: count,
        })
      : title;

  return (
    <div className="min-w-0">
      <button
        type="button"
        aria-label={accessibleLabel}
        aria-expanded={open}
        onClick={toggle}
        className={cn(
          "text-muted-foreground hover:text-foreground flex w-full items-center gap-2.5",
          "py-3 text-start text-[0.8125rem] transition-colors",
          open && "text-foreground",
        )}
      >
        <ChevronRight
          className={cn(
            "size-3.5 shrink-0 transition-transform",
            open
              ? "rotate-90 text-[var(--settings-accent)] rtl:-rotate-90"
              : "text-muted-foreground",
          )}
          aria-hidden="true"
        />
        <span className="min-w-0 font-medium">{title}</span>
        {typeof count === "number" ? (
          <span aria-hidden="true" className="text-muted-foreground ms-auto shrink-0 text-xs">
            {numberText(count)}
          </span>
        ) : null}
      </button>
      {open ? (
        <div
          ref={contentRef}
          className={cn(
            "ms-[6px] border-s-2 border-[var(--settings-accent-line)] ps-[15px]",
            "settings-field-list",
          )}
        >
          {children}
        </div>
      ) : null}
    </div>
  );
}
