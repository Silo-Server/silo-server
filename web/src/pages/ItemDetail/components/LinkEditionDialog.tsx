import { useId, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Loader2, Search } from "lucide-react";
import { RadioGroup } from "radix-ui";

import type { BookEdition } from "@/api/types";
import { bookFormatsText } from "@/components/BookCardLine";
import MediaCardArtwork from "@/components/MediaCardArtwork";
import { loadErrorDescription } from "@/components/loadErrorDescription";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { RadioDot } from "@/components/ui/radio-group";
import { bookChangeErrorText, bookChangeRefusal, useChangeBook } from "@/hooks/queries/admin/books";
import { createCatalogSearchState, fetchCatalogPage } from "@/hooks/queries/catalog";
import { useCatalogItemDetail } from "@/hooks/queries/catalogRead";
import { catalogKeys } from "@/hooks/queries/keys";
import { useDebounce } from "@/hooks/useDebounce";
import { useAppLanguage, useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatHoursMinutes } from "@/lib/audiobooks/duration";
import { artworkQuery } from "@/lib/artworkWidths";
import { bookOf } from "@/lib/books";
import { cn } from "@/lib/utils";

import { editionLine, editionName } from "./bookText";
import { formatPageCount, metadataLine } from "./versionFormatUtils";

type FoundBook = Awaited<ReturnType<typeof fetchCatalogPage>>["items"][number];

/** The value for every edition of the book, beside those of its editions. */
const ALL = "all";
/** The value after the book's editions changed: nothing, until something is chosen again. */
const NONE = "";
const RESULTS = 20;

function useBookSearch(text: string) {
  const query = text.trim();
  return useQuery({
    queryKey: [...catalogKeys.all, "linkEdition", query],
    queryFn: ({ signal }) => {
      const state = createCatalogSearchState("query", { q: query });
      state.query_definition = { ...state.query_definition, media_scope: "book" };
      return fetchCatalogPage(state, RESULTS, 0, { signal, artwork: artworkQuery("searchThumb") });
    },
    enabled: query !== "",
    staleTime: 0,
  });
}

/** Links another book, or one of its editions, to the book of the page. */
export default function LinkEditionDialog({
  open,
  onClose,
  bookId,
  title,
}: {
  open: boolean;
  onClose: () => void;
  bookId: string;
  title: string;
}) {
  return (
    <Dialog open={open} onOpenChange={(next) => !next && onClose()}>
      <DialogContent className="flex flex-col gap-0 overflow-hidden rounded-2xl p-0 max-sm:inset-0 max-sm:h-dvh max-sm:max-h-none max-sm:w-dvw max-sm:max-w-none max-sm:translate-x-0 max-sm:translate-y-0 max-sm:rounded-none max-sm:border-0 sm:max-w-[35rem]">
        {open ? <LinkEditionForm bookId={bookId} title={title} onClose={onClose} /> : null}
      </DialogContent>
    </Dialog>
  );
}

function LinkEditionForm({
  bookId,
  title,
  onClose,
}: {
  bookId: string;
  title: string;
  onClose: () => void;
}) {
  const t = useT();
  const labelId = useId();
  // The other book mostly has the same title.
  const [text, setText] = useState(title);
  const search = useBookSearch(useDebounce(text, 300));
  const results = (search.data?.items ?? []).filter((found) => found.content_id !== bookId);
  const [pickedId, setPickedId] = useState<string | null>(null);
  const picked = results.find((found) => found.content_id === pickedId);
  const [editionId, setEditionId] = useState(ALL);
  const change = useChangeBook(bookId);
  const lookup = useCatalogItemDetail(picked?.content_id);
  const editions = lookup.data ? bookOf(lookup.data).editions : [];
  const edition = editions.find((candidate) => candidate.content_id === editionId);
  // A choice, and the server's refusal of it, is about the editions that the book had then.
  const editionIds = editions
    .map((candidate) => candidate.content_id)
    .sort()
    .join();
  const [chosenAmong, setChosenAmong] = useState("");
  if (pickedId && !picked && search.isSuccess) setPickedId(null);
  if (lookup.data && editionIds !== chosenAmong) {
    setChosenAmong(editionIds);
    if (chosenAmong) setEditionId(NONE);
  }
  const mustChoose = editions.length > 1 || editionId === NONE;
  // Somebody recorded that the two are different books. Only an edition by its own ID joins then.
  const separated = bookChangeRefusal(change.error) === "separated";
  const everyEdition = separated
    ? // With one there is nothing to choose: linking anyway means that one.
      editions.length === 1
      ? editions[0]
      : undefined
    : picked;
  const target = editionId === ALL ? everyEdition : edition;
  const canLink = Boolean(target) && lookup.isSuccess && !lookup.isFetching && !change.isPending;

  function pick(id: string) {
    setPickedId(id);
    setEditionId(ALL);
    setChosenAmong("");
    change.reset();
  }

  function link() {
    if (!picked || !target || !canLink) return;
    change.mutate(
      {
        action: "link",
        contentId: target.content_id,
        message: t("web.detail.books.link.linked", { title: picked.title }),
      },
      { onSuccess: onClose },
    );
  }

  return (
    <>
      <div className="border-border shrink-0 border-b px-4 py-4 pe-12 sm:px-6">
        <DialogTitle className="text-[1.0625rem] font-semibold">
          {t("web.detail.books.link.title")}
        </DialogTitle>
      </div>
      <div className="overlay-scroll min-h-0 flex-1 space-y-5 overflow-y-auto px-4 py-5 sm:px-6">
        <DialogDescription className="text-[0.84375rem] leading-relaxed">
          {t("web.detail.books.link.description")}
        </DialogDescription>
        <div className="relative">
          <Search
            className="text-muted-foreground pointer-events-none absolute start-3 top-1/2 size-4 -translate-y-1/2"
            aria-hidden="true"
          />
          <Input
            type="search"
            value={text}
            onChange={(event) => {
              setText(event.target.value);
              change.reset();
            }}
            onFocus={(event) => event.target.select()}
            aria-label={t("web.detail.books.link.search")}
            placeholder={t("web.detail.books.link.search")}
            className="h-11 ps-10 sm:h-[2.375rem]"
          />
        </div>
        <div aria-busy={search.isFetching || undefined}>
          {search.isError ? (
            <p role="alert" className="text-destructive text-sm">
              {loadErrorDescription(search.error)}
            </p>
          ) : results.length === 0 ? (
            <p role="status" className="text-muted-foreground flex items-center gap-2 text-sm">
              {search.isFetching ? (
                <>
                  <Loader2 className="size-4 animate-spin" aria-hidden="true" />
                  {t("web.detail.books.link.searching")}
                </>
              ) : text.trim() ? (
                t("web.detail.books.link.nothingFound")
              ) : null}
            </p>
          ) : (
            <>
              <span id={labelId} className="sr-only">
                {t("web.detail.books.link.results")}
              </span>
              <RadioGroup.Root
                aria-labelledby={labelId}
                value={picked?.content_id ?? null}
                onValueChange={pick}
                className="grid grid-cols-[minmax(0,1fr)] gap-1"
              >
                {results.map((found) => (
                  <FoundBookRow key={found.content_id} found={found} />
                ))}
              </RadioGroup.Root>
            </>
          )}
        </div>
        {lookup.isError ? (
          <p role="alert" className="text-destructive text-sm">
            {loadErrorDescription(lookup.error)}
          </p>
        ) : null}
        {picked && mustChoose ? (
          <EditionChoice
            editions={editions}
            title={picked.title}
            value={editionId}
            onChange={(id) => {
              setEditionId(id);
              if (!separated) change.reset();
            }}
            allowAll={!separated}
          />
        ) : null}
        {change.isError ? (
          <p
            role="alert"
            className="border-warning/40 bg-warning/10 rounded-xl border px-3.5 py-3 text-sm leading-relaxed"
          >
            {separated && mustChoose
              ? t("web.detail.books.link.refused.separatedChoose")
              : bookChangeErrorText(change.error)}
          </p>
        ) : null}
      </div>
      <div className="border-border flex shrink-0 justify-end gap-2 border-t px-4 pt-4 pb-[calc(1rem+env(safe-area-inset-bottom))] sm:px-6">
        <DialogClose asChild>
          <Button variant="ghost" className="h-11 sm:h-9">
            {t("common.cancel")}
          </Button>
        </DialogClose>
        <Button className="h-11 flex-1 sm:h-9 sm:flex-none" disabled={!canLink} onClick={link}>
          {change.isPending || lookup.isFetching ? (
            <Loader2 className="animate-spin" aria-hidden="true" />
          ) : null}
          {t(separated ? "web.detail.books.link.confirmAnyway" : "web.detail.books.link.confirm")}
        </Button>
      </div>
    </>
  );
}

const ROW_CLASS =
  "group/radio hover:bg-foreground/5 focus-visible:ring-ring data-[state=checked]:bg-surface-raised grid w-full items-center gap-3.5 rounded-xl px-2.5 py-2 text-start outline-none focus-visible:ring-2";

function FoundBookRow({ found }: { found: FoundBook }) {
  const t = useT();
  useAppLanguage();
  const { book } = found;
  const square = book?.formats.length === 1 && book.formats[0] === "audiobook";
  return (
    <RadioGroup.Item
      value={found.content_id}
      className={cn(ROW_CLASS, "grid-cols-[2.75rem_minmax(0,1fr)_1.25rem]")}
    >
      <span className="block overflow-hidden rounded-md">
        <MediaCardArtwork
          src={found.poster_url}
          alt=""
          mediaType="book"
          thumbhash={found.poster_thumbhash}
          square={square}
          scrim="none"
          lazy
        />
      </span>
      <span className="min-w-0">
        <span dir="auto" className="block text-sm font-semibold wrap-anywhere">
          {found.title}
        </span>
        <span className="text-muted-foreground block text-[0.78125rem] wrap-anywhere">
          {metadataLine([
            book && bookFormatsText(t, book.formats),
            joinList(found.authors ?? []),
            book?.duration_seconds
              ? formatHoursMinutes(book.duration_seconds)
              : formatPageCount(book?.page_count),
          ])}
        </span>
      </span>
      <RadioDot />
    </RadioGroup.Item>
  );
}

/** Every edition of the picked book, or one of them. */
function EditionChoice({
  editions,
  title,
  value,
  onChange,
  allowAll,
}: {
  editions: BookEdition[];
  title: string;
  value: string;
  onChange: (id: string) => void;
  allowAll: boolean;
}) {
  const t = useT();
  const labelId = useId();
  return (
    <div className="border-border space-y-1.5 border-t pt-4">
      <p id={labelId} className="text-sm font-medium wrap-anywhere">
        {t("web.detail.books.link.which", { title })}
      </p>
      <RadioGroup.Root
        aria-labelledby={labelId}
        value={value}
        onValueChange={onChange}
        className="grid grid-cols-[minmax(0,1fr)] gap-1"
      >
        {allowAll ? (
          <RadioGroup.Item
            value={ALL}
            className={cn(ROW_CLASS, "min-h-11 grid-cols-[minmax(0,1fr)_1.25rem]")}
          >
            <span className="text-sm font-medium">
              {t("web.detail.books.link.allEditions", { count: editions.length })}
            </span>
            <RadioDot />
          </RadioGroup.Item>
        ) : null}
        {editions.map((edition) => {
          const name = editionName(edition);
          const format = bookFormatsText(t, [edition.format]);
          return (
            <RadioGroup.Item
              key={edition.content_id}
              value={edition.content_id}
              className={cn(ROW_CLASS, "min-h-11 grid-cols-[minmax(0,1fr)_1.25rem]")}
            >
              <span className="min-w-0">
                <span dir="auto" className="block text-sm font-medium wrap-anywhere">
                  {name}
                </span>
                <span className="text-muted-foreground block text-[0.78125rem] wrap-anywhere">
                  {metadataLine([name !== format && format, editionLine(edition, editions)])}
                </span>
              </span>
              <RadioDot />
            </RadioGroup.Item>
          );
        })}
      </RadioGroup.Root>
    </div>
  );
}
