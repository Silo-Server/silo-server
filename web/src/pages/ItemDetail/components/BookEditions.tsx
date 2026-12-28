import type { ReactNode } from "react";
import { BookOpen, Headphones, Image, MoreHorizontal, Unlink } from "lucide-react";

import type { BookDetail, BookEdition } from "@/api/types";
import { MediaActionIcon } from "@/components/mediaActionIcons";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { useAppLanguage, useT } from "@/i18n";
import { cn } from "@/lib/utils";

import { editionLine, editionName, editionProgressText } from "./bookText";

const FORMATS = [
  { format: "audiobook", label: "web.catalog.mediaType.audiobooks", icon: Headphones },
  { format: "ebook", label: "web.catalog.mediaType.ebooks", icon: BookOpen },
] as const;

/** What a curator can do with one edition. Absent actions are not offered. */
export interface EditionActions {
  onEdit: (edition: BookEdition) => void;
  onMatch: (edition: BookEdition) => void;
  /** Only for a curator who may change every edition of the book. */
  onDescribeBook?: (edition: BookEdition) => void;
  onMoveOut?: (edition: BookEdition) => void;
  /** Only for an administrator. */
  onHistory?: (edition: BookEdition) => void;
}

/** The audiobooks and ebooks of a book, by format; the selected one is what the page describes. */
export default function BookEditions({
  book,
  selected,
  progressOf,
  onSelect,
  actions,
}: {
  book: BookDetail;
  selected: BookEdition;
  /** How far the profile is into an edition that it began, from 0 to 1. */
  progressOf: (edition: BookEdition) => number | undefined;
  onSelect: (edition: BookEdition) => void;
  actions?: EditionActions;
}) {
  const t = useT();
  return (
    <section>
      <h2 className="mb-3 text-xl font-semibold tracking-tight">
        {t("web.detail.books.editions")}
      </h2>
      <div className="grid grid-cols-[minmax(0,1fr)] gap-4">
        {FORMATS.map(({ format, label, icon: Icon }) => {
          const editions = book.editions.filter((edition) => edition.format === format);
          if (editions.length === 0) return null;
          return (
            <div key={format}>
              <h3 className="text-muted-foreground mb-1.5 flex items-center gap-2 text-[0.8125rem] font-semibold">
                <Icon className="size-3.5" aria-hidden="true" />
                {t(label)}
              </h3>
              <ul>
                {editions.map((edition) => (
                  <EditionRow
                    key={edition.content_id}
                    edition={edition}
                    book={book}
                    selected={edition === selected}
                    progress={progressOf(edition)}
                    onSelect={() => onSelect(edition)}
                    menu={actions && <EditionMenu edition={edition} actions={actions} />}
                  />
                ))}
              </ul>
            </div>
          );
        })}
      </div>
    </section>
  );
}

function EditionRow({
  edition,
  book,
  selected,
  progress,
  onSelect,
  menu,
}: {
  edition: BookEdition;
  book: BookDetail;
  selected: boolean;
  progress: number | undefined;
  onSelect: () => void;
  menu?: ReactNode;
}) {
  const t = useT();
  // The lines come from plain helpers.
  useAppLanguage();
  const name = editionName(edition);
  const line = editionLine(edition, book.editions);
  let state: string | undefined;
  if (progress !== undefined) state = editionProgressText(edition, progress);
  else if (edition.played) {
    state = t(
      edition.format === "audiobook"
        ? "web.audiobooks.detail.finished"
        : "web.detail.manga.readStatus",
    );
  }
  return (
    <li
      className={cn(
        "relative -mx-2.5 grid items-center gap-x-5 gap-y-1.5 rounded-xl py-3 ps-2.5 pe-1.5 transition-colors sm:-ms-4 sm:me-0 sm:ps-4 sm:pe-2.5",
        menu
          ? "grid-cols-[minmax(0,1fr)_2.75rem] sm:grid-cols-[minmax(0,1fr)_10.625rem_2.25rem]"
          : "grid-cols-[minmax(0,1fr)] sm:grid-cols-[minmax(0,1fr)_10.625rem]",
        selected ? "bg-surface-raised" : "hover:bg-foreground/5",
      )}
    >
      <button
        type="button"
        aria-pressed={selected}
        aria-label={t("web.detail.books.switchEdition", {
          edition: [name, line, state].filter(Boolean).join(", "),
        })}
        onClick={onSelect}
        className="focus-visible:ring-ring absolute inset-0 rounded-xl outline-none focus-visible:ring-2"
      />
      <div className="pointer-events-none min-w-0" aria-hidden="true">
        <div className="flex flex-wrap items-center gap-x-2.5 gap-y-1 text-[0.9375rem] font-semibold">
          <span dir="auto" className="min-w-0 wrap-anywhere">
            {name}
          </span>
          {selected ? (
            <span className="bg-primary text-primary-foreground rounded-full px-2.5 py-0.5 text-[0.71875rem] font-semibold">
              {t("web.detail.books.selected")}
            </span>
          ) : null}
        </div>
        {line ? (
          <div className="text-muted-foreground text-[0.8125rem] wrap-anywhere">{line}</div>
        ) : null}
      </div>
      {state ? (
        <div
          aria-hidden="true"
          className="text-foreground/80 pointer-events-none text-[0.78125rem] max-sm:row-start-2 sm:text-end"
        >
          {state}
          {progress !== undefined ? (
            <div className="bg-foreground/15 mt-1.5 h-1 max-w-[11.25rem] overflow-hidden rounded-full sm:max-w-none">
              <div
                className="bg-primary h-full rounded-full"
                style={{ width: `${progress * 100}%` }}
              />
            </div>
          ) : null}
        </div>
      ) : null}
      {menu ? (
        <div className="relative col-start-2 row-span-full row-start-1 sm:col-start-3 sm:row-span-1">
          {menu}
        </div>
      ) : null}
    </li>
  );
}

function EditionMenu({ edition, actions }: { edition: BookEdition; actions: EditionActions }) {
  const t = useT();
  const { onDescribeBook, onMoveOut, onEdit, onMatch, onHistory } = actions;
  return (
    <DropdownMenu modal={false}>
      <DropdownMenuTrigger asChild>
        <Button
          variant="ghost"
          size="icon"
          className="text-foreground/80 size-11 rounded-full sm:size-9"
          aria-label={t("web.detail.books.editionActions", { edition: editionName(edition) })}
        >
          <MoreHorizontal className="size-4" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="*:max-sm:min-h-11">
        {onDescribeBook ? (
          <DropdownMenuItem onSelect={() => onDescribeBook(edition)}>
            <Image aria-hidden="true" />
            {t("web.detail.books.link.describeBook")}
          </DropdownMenuItem>
        ) : null}
        {onMoveOut ? (
          <DropdownMenuItem onSelect={() => onMoveOut(edition)}>
            <Unlink aria-hidden="true" />
            {t("web.detail.books.link.moveOut")}
          </DropdownMenuItem>
        ) : null}
        <DropdownMenuItem onSelect={() => onEdit(edition)}>
          <MediaActionIcon action="editMetadata" />
          {t("web.detail.actions.editMetadata")}
        </DropdownMenuItem>
        <DropdownMenuItem onSelect={() => onMatch(edition)}>
          <MediaActionIcon action="matchItem" />
          {t("web.detail.actions.matchItem")}
        </DropdownMenuItem>
        {onHistory ? (
          <DropdownMenuItem onSelect={() => onHistory(edition)}>
            <MediaActionIcon action="viewPlayHistory" />
            {t("web.item.menu.viewPlayHistory")}
          </DropdownMenuItem>
        ) : null}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
