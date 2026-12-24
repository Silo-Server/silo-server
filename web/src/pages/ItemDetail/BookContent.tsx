import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { Link, useLocation, useNavigate } from "react-router";

import type { BookDetail, BookEdition, ItemDetail } from "@/api/types";
import MediaCardArtwork from "@/components/MediaCardArtwork";
import PageBack from "@/components/PageBack";
import { useAmbientColor } from "@/hooks/useAmbientColor";
import { numberText, useAppLanguage, useT, type Translate } from "@/i18n";
import { formatHoursMinutes } from "@/lib/audiobooks/duration";
import { bookOf, partWayPercent, playerFilesOf } from "@/lib/books";
import { formatLocale } from "@/lib/appLocale";
import { ChaptersSection } from "@/pages/audiobooks/components/ChaptersSection";
import { RelatedRail } from "@/pages/audiobooks/components/RelatedRail";

import BookActions from "./components/BookActions";
import BookEditions from "./components/BookEditions";
import { ebookFormats, namesOf } from "./components/bookText";
import DetailOverview from "./components/DetailOverview";
import EditionFiles from "./components/EditionFiles";
import { hasMachineTranslation } from "./components/machineTranslation";
import MetadataBadges from "./components/MetadataBadges";
import ScoreRow from "./components/ScoreRow";
import { useBookCurator } from "./useBookCurator";
import { useBookPlayer, type BookPlayer } from "./useBookPlayer";

import "@/pages/audiobooks/audiobooks.css";

/** A Library-tab browse filtered to one rule, else the same query in the catalog. */
function filteredBrowseHref(field: "series" | "genre", value: string, libraryId?: number): string {
  const params = new URLSearchParams(
    libraryId ? { tab: "library" } : { source: "query", type: "book" },
  );
  if (field === "genre") {
    params.set("genre", value);
  } else {
    params.set("groups[0][rules][0][field]", field);
    params.set("groups[0][rules][0][op]", "is");
    params.set("groups[0][rules][0][value]", value);
  }
  return `${libraryId ? `/library/${libraryId}` : "/catalog"}?${params.toString()}`;
}

/**
 * The edition that the page describes: the one in the address, else the one the profile used last.
 * Selecting another replaces the address, as episodes do, so Back leaves the page.
 */
function useSelectedEdition(item: ItemDetail, book: BookDetail) {
  const navigate = useNavigate();
  const { pathname, search } = useLocation();
  // Stays while the page is open, though playing another edition makes that one the last used.
  const [first] = useState(item.play_content_id);
  const byId = (id: string | null | undefined) =>
    book.editions.find((edition) => edition.content_id === id);
  const selected =
    byId(new URLSearchParams(search).get("edition")) ??
    byId(first) ??
    byId(item.play_content_id) ??
    book.editions[0];

  function select(edition: BookEdition) {
    if (edition === selected) return;
    const params = new URLSearchParams(search);
    params.delete("play");
    params.delete("restart");
    params.set("edition", edition.content_id);
    navigate({ pathname, search: params.toString() }, { replace: true });
  }
  return [selected, select] as const;
}

/**
 * Starts the audiobook that a link asked to play, once: the address then no longer asks for it, so
 * neither a reload nor Back plays it again. An edition that the book has no longer plays nothing.
 */
function usePlayFromAddress(book: BookDetail, shown: BookEdition | undefined, player: BookPlayer) {
  const navigate = useNavigate();
  const { key, pathname, search, state } = useLocation();
  const handled = useRef<string>(undefined);
  useEffect(() => {
    const params = new URLSearchParams(search);
    if (params.get("play") !== "1" || handled.current === key) return;
    handled.current = key;
    const editionId = params.get("edition") ?? shown?.content_id;
    const restart = params.get("restart") === "1";
    params.delete("play");
    params.delete("restart");
    navigate({ pathname, search: params.toString() }, { replace: true, state });

    function play(edition: BookEdition | undefined) {
      if (edition?.format !== "audiobook" || edition.files.length === 0) return;
      if (restart) player.playAt(edition, 0);
      else if (!player.isPlaying(edition)) void player.toggle(edition);
    }
    const edition = book.editions.find(({ content_id: id }) => id === editionId);
    if (edition || !editionId) play(edition);
    // It can be newer than this copy of the page.
    else player.readAgain(editionId).then(play, () => undefined);
  }, [book, key, navigate, pathname, player, search, shown, state]);
}

/** The page of a book. An audiobook or ebook that has no book yet is shown as one. */
export default function BookContent({
  item,
  libraryId,
  showAdvisoryAge,
}: {
  item: ItemDetail & { type: "book" | "audiobook" | "ebook" };
  libraryId?: number;
  showAdvisoryAge?: boolean;
}) {
  const t = useT();
  useAmbientColor(item.poster_thumbhash);
  const book = useMemo(() => bookOf(item), [item]);
  const player = useBookPlayer(item, book, libraryId);
  const [edition, select] = useSelectedEdition(item, book);
  usePlayFromAddress(book, edition, player);
  const curator = useBookCurator(item, book, libraryId);
  const audio = edition?.format === "audiobook";
  const files = useMemo(() => (edition ? playerFilesOf(edition) : []), [edition]);
  const authors = namesOf(book.authors);
  const narrators = audio ? namesOf(edition.narrators) : "";
  const hasBadges = Boolean(item.content_rating) || Boolean(showAdvisoryAge && item.advisory_age);

  return (
    <div className="relative isolate">
      {item.poster_thumbhash ? <div aria-hidden="true" className="audiobook-tint" /> : null}
      <PageBack />
      <div
        className="page-shell-wide audiobook-detail-grid audiobook-detail-grid--ebook pt-16 pb-14 sm:pt-20 lg:pt-24"
        style={edition && player.isOpen(edition) ? { paddingBottom: "8rem" } : undefined}
      >
        <div className="audiobook-detail-side">
          <div className="audiobook-detail-cover overflow-hidden rounded-xl shadow-[0_24px_48px_-20px_rgb(0_0_0/0.85)] lg:rounded-2xl">
            <MediaCardArtwork
              src={item.poster_url}
              alt={item.title}
              mediaType="book"
              thumbhash={item.poster_thumbhash}
              // Audiobooks come with square covers.
              square={book.formats.length === 1 && book.formats[0] === "audiobook"}
              scrim="none"
              priority
            />
          </div>
          {edition ? (
            <BookActions
              item={item}
              book={book}
              edition={edition}
              player={player}
              libraryId={libraryId}
              onSelect={select}
              menu={curator.menu}
            />
          ) : null}
        </div>

        <header className="audiobook-detail-head grid grid-cols-[minmax(0,1fr)] gap-1.5 md:pt-1 lg:gap-2 lg:pt-3">
          {book.series ? (
            <Link
              to={filteredBrowseHref("series", book.series.name, libraryId)}
              className="text-foreground/80 hover:text-foreground w-fit text-sm font-semibold transition-colors"
            >
              {book.series.index === undefined
                ? book.series.name
                : t("web.audiobooks.detail.seriesBook", {
                    series: book.series.name,
                    number: book.series.index,
                  })}
            </Link>
          ) : null}
          <h1 className="bidi-text font-display text-2xl leading-[1.08] font-extrabold tracking-[-0.03em] text-balance sm:text-4xl lg:mb-1 lg:text-5xl">
            {item.title}
          </h1>
          {authors ? (
            <p className="text-foreground/80 text-sm sm:text-base">
              {t("web.detail.books.byAuthor", {
                label: (chunks) => <span>{chunks}</span>,
                name: (chunks) => <span className="text-foreground font-semibold">{chunks}</span>,
                author: authors,
              })}
            </p>
          ) : null}
          {narrators ? (
            <p className="text-foreground/80 text-sm sm:text-base">
              {t("web.detail.books.narratedBy", {
                label: (chunks) => <span>{chunks}</span>,
                name: (chunks) => <span className="text-foreground font-semibold">{chunks}</span>,
                narrator: narrators,
              })}
            </p>
          ) : null}
        </header>

        <div className="audiobook-detail-body grid grid-cols-[minmax(0,1fr)] gap-10 lg:gap-12">
          <div className="grid grid-cols-[minmax(0,1fr)] gap-6">
            {edition ? <EditionFacts edition={edition} /> : null}
            {hasBadges || item.ratings?.length ? (
              <div className="flex flex-wrap items-center gap-x-5 gap-y-2">
                {hasBadges ? (
                  <MetadataBadges
                    contentRating={item.content_rating || undefined}
                    advisoryAge={showAdvisoryAge ? (item.advisory_age ?? undefined) : undefined}
                    advisorySource={item.advisory_source || undefined}
                  />
                ) : null}
                {item.ratings?.length ? <ScoreRow ratings={item.ratings} /> : null}
              </div>
            ) : null}
            {item.overview ? (
              <div className="max-w-[68ch]">
                <DetailOverview
                  key={item.content_id}
                  overview={item.overview}
                  clamp
                  clampLines={4}
                  machineTranslated={hasMachineTranslation(item.machine_translated_fields)}
                />
              </div>
            ) : null}
            {item.genres?.length ? (
              <div className="flex flex-wrap gap-2">
                {item.genres.map((genre) => (
                  <Link
                    key={genre}
                    to={filteredBrowseHref("genre", genre, libraryId)}
                    className="metadata-badge hover:bg-foreground/10 transition-colors"
                  >
                    {genre}
                  </Link>
                ))}
              </div>
            ) : null}
          </div>

          {edition && book.editions.length > 1 ? (
            <BookEditions
              book={book}
              selected={edition}
              progressOf={(other) => {
                const position = other.format === "audiobook" ? player.positionOf(other) : 0;
                return position && other.duration_seconds
                  ? Math.min(1, position / other.duration_seconds)
                  : other.progress_ratio;
              }}
              onSelect={select}
              actions={curator.editionActions}
            />
          ) : null}

          {edition && audio ? (
            <ChaptersSection
              key={edition.content_id}
              files={files}
              currentPositionSeconds={player.positionOf(edition) ?? null}
              onSelect={(seconds) => player.playAt(edition, seconds)}
            />
          ) : null}

          <BookRails item={item} book={book} authors={authors} />

          {edition ? <EditionFiles edition={edition} /> : null}
        </div>
      </div>
      {curator.dialogs}
    </div>
  );
}

function Fact({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="min-w-0">
      <dt className="text-muted-foreground text-xs">{label}</dt>
      <dd className="truncate text-[0.9375rem] font-semibold">{children}</dd>
    </div>
  );
}

function EditionFacts({ edition }: { edition: BookEdition }) {
  const t = useT();
  // The formats and the length come from plain helpers.
  useAppLanguage();
  const audio = edition.format === "audiobook";
  const formats = audio ? "" : ebookFormats(edition);
  const { duration_seconds: duration, page_count: pages, chapters, year, publisher } = edition;
  if (!formats && !duration && !pages && chapters.length === 0 && !year && !publisher) return null;
  return (
    <dl className="border-border/60 flex flex-wrap gap-x-9 gap-y-3 border-y py-4">
      {duration ? (
        <Fact label={t("web.audiobooks.detail.length")}>{formatHoursMinutes(duration)}</Fact>
      ) : null}
      {chapters.length > 0 ? (
        <Fact label={t("web.audiobooks.chapters.heading")}>{numberText(chapters.length)}</Fact>
      ) : null}
      {formats ? <Fact label={t("web.detail.mediaInfo.row.format")}>{formats}</Fact> : null}
      {pages ? (
        <Fact label={t("web.detail.books.pages")}>{pages.toLocaleString(formatLocale())}</Fact>
      ) : null}
      {year ? <Fact label={t("web.audiobooks.detail.released")}>{numberText(year)}</Fact> : null}
      {publisher ? (
        <Fact label={t("web.audiobooks.detail.publisher")}>
          <span dir="auto">{publisher}</span>
        </Fact>
      ) : null}
    </dl>
  );
}

type RelatedBook = BookDetail["related"]["similar"][number];

/** A book of a row: finished, how far the profile is, else its length. */
function railItem(t: Translate, entry: RelatedBook) {
  let subtitle: string | undefined;
  if (entry.played) subtitle = t("web.audiobooks.detail.finished");
  else if (entry.progress_ratio) {
    subtitle = t("web.detail.manga.percent", { percent: partWayPercent(entry.progress_ratio) });
  } else if (entry.duration_seconds) subtitle = formatHoursMinutes(entry.duration_seconds);
  return {
    content_id: entry.content_id,
    title: entry.title,
    poster_url: entry.poster_url,
    poster_thumbhash: entry.poster_thumbhash,
    subtitle,
    progress: entry.played ? undefined : entry.progress_ratio,
  };
}

function BookRails({
  item,
  book,
  authors,
}: {
  item: ItemDetail;
  book: BookDetail;
  authors: string;
}) {
  const t = useT();
  useAppLanguage();
  const { series, related } = book;
  return (
    <>
      {series && series.entries.length > 0 ? (
        <RelatedRail
          key={`series:${item.content_id}`}
          heading={t("web.detail.books.inSeries", { series: series.name })}
          items={series.entries.map((entry) => ({
            ...railItem(t, entry),
            kicker:
              entry.series_index === undefined
                ? undefined
                : t("web.detail.books.bookNumber", { number: entry.series_index }),
            highlight: entry.content_id === item.content_id,
          }))}
        />
      ) : null}
      <RelatedRail
        key={`author:${item.content_id}`}
        heading={
          authors
            ? t("web.detail.books.alsoByAuthor", { author: authors })
            : t("web.detail.books.alsoByThisAuthor")
        }
        items={related.also_by_author.map((entry) => railItem(t, entry))}
      />
      <RelatedRail
        key={`similar:${item.content_id}`}
        heading={t("web.detail.books.youMightAlsoLike")}
        items={related.similar.map((entry) => railItem(t, entry))}
      />
    </>
  );
}
