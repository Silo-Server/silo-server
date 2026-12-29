import { useMemo, useRef, useState, type MouseEvent, type ReactNode } from "react";
import { Link } from "react-router";
import { BookOpen, Info, Pause, Play } from "lucide-react";

import type { BookFormat, ItemDetail } from "@/api/types";
import MediaItemMenu from "@/components/MediaItemMenu";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import type { BookItem, BooksHomeSeries } from "@/hooks/queries/booksHome";
import { useCatalogItemDetail } from "@/hooks/queries/catalogRead";
import { homeDismissalForCard } from "@/hooks/queries/homeDismissals";
import { useAmbientColor } from "@/hooks/useAmbientColor";
import { numberText, useT, type Translate } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { buildChapterList, findChapterAt, totalAudiobookDuration } from "@/lib/audiobooks/chapters";
import { formatListeningTimeLeft } from "@/lib/audiobooks/duration";
import { audiobookFilesFromVersions } from "@/lib/audiobooks/files";
import { buildItemHref, buildMediaPlayHref, cardTarget } from "@/lib/mediaNavigation";
import { cn } from "@/lib/utils";
import { useAudiobookPlaybackController } from "@/pages/audiobooks/player/audiobookPlaybackContext";
import BookCover from "./BookCover";
import "./booksHome.css";
import SeriesRow from "./SeriesRow";

/** How many other started books show before "Show more". */
const OTHERS_SHOWN = 4;
/** With this many beside the current one, a format can have more in progress than the server sends. */
const OTHERS_SENT = 19;

function percentOf(position: number | undefined, duration: number | undefined): number {
  if (!position || !duration || duration <= 0) return 0;
  return Math.min(100, Math.max(0, (position / duration) * 100));
}

/** An audiobook has time left. An ebook's progress is a share of the book, not a time. */
function leftOf(t: Translate, item: BookItem, position?: number, duration?: number) {
  return item.type === "ebook"
    ? t("web.home.continueWatching.percentRead", {
        percent: Math.round(percentOf(position, duration)),
      })
    : formatListeningTimeLeft(position, duration);
}

function ProgressBar({ percent, className }: { percent: number; className?: string }) {
  return (
    <span className={cn("bg-foreground/15 block w-full overflow-hidden rounded-full", className)}>
      <span className="bg-primary block h-full rounded-full" style={{ width: `${percent}%` }} />
    </span>
  );
}

/** The panel at the top of the page, in the colour of the book's cover. */
export function BookPanel({
  item,
  libraryId,
  line,
  children,
  below,
}: {
  item: BookItem;
  libraryId: number;
  /** The line above the title. */
  line?: string;
  /** What stands under the title and the authors. */
  children: ReactNode;
  below?: ReactNode;
}) {
  useAmbientColor(item.poster_thumbhash);
  const target = cardTarget(item);
  const href = buildItemHref({ contentId: target.contentId, libraryId });
  return (
    <div className="books-home-panel rounded-3xl p-5 sm:p-8">
      <div className="grid grid-cols-[minmax(0,1fr)] items-center gap-6 sm:grid-cols-[auto_minmax(0,1fr)] sm:gap-9">
        <ViewTransitionLink
          to={href}
          itemType={target.type}
          className="mx-auto block rounded-lg shadow-[0_22px_44px_-14px_rgb(0_0_0/0.7)] sm:mx-0"
        >
          <BookCover
            item={item}
            alt={item.title}
            priority
            className="rounded-lg [--cover:15rem] xl:[--cover:16.5rem]"
          />
        </ViewTransitionLink>
        <div className="min-w-0">
          {line ? <p className="text-foreground/80 text-sm sm:text-[0.9375rem]">{line}</p> : null}
          <h1 className="font-display mt-1 text-3xl leading-[1.08] font-extrabold tracking-[-0.03em] text-balance lg:text-[2.625rem]">
            {item.title}
          </h1>
          {item.authors?.length ? (
            <p className="text-foreground/80 mt-1.5 text-base">{joinList(item.authors)}</p>
          ) : null}
          {children}
        </div>
      </div>
      {below}
    </div>
  );
}

interface CurrentBookProps {
  /** The started books, the last one used first. */
  books: BookItem[];
  series?: BooksHomeSeries;
  libraryId: number;
  /** The one format that the page shows, if it shows one. */
  format?: BookFormat;
}

/** The book in progress, ready to go on with, its place in its series, and the other started ones. */
export default function CurrentBook({ books, series, libraryId, format }: CurrentBookProps) {
  const t = useT();
  const [current, ...others] = books;
  if (!current) return null;
  const place = series?.books.find((book) => book.item.content_id === series.next_content_id);
  return (
    <section
      aria-label={t(
        current.type === "ebook"
          ? "web.audiobooks.hero.nowReading"
          : "web.audiobooks.hero.ariaLabel",
      )}
      className={cn(
        "grid grid-cols-[minmax(0,1fr)] gap-5",
        others.length > 0 && "xl:grid-cols-[minmax(0,1fr)_21.25rem]",
      )}
    >
      <BookPanel
        item={current}
        libraryId={libraryId}
        line={
          series && place
            ? t("web.books.home.bookInSeries", {
                number: numberText(place.position),
                series: series.name,
              })
            : undefined
        }
        below={
          series ? (
            <div className="border-foreground/15 mt-7 hidden border-t pt-5 sm:block">
              <SeriesRow series={series} libraryId={libraryId} state="now" size="small" />
            </div>
          ) : null
        }
      >
        <ResumeControls item={current} libraryId={libraryId} />
      </BookPanel>
      {others.length > 0 ? (
        <OtherBooks books={others} libraryId={libraryId} format={format} />
      ) : null}
    </section>
  );
}

/** Where the profile is in the book, and the buttons to go on. */
function ResumeControls({ item, libraryId }: { item: BookItem; libraryId: number }) {
  const t = useT();
  const playback = useAudiobookPlaybackController();
  // The card has no chapters or files; the edition's own page fills in both, and with the files
  // the button resumes in place.
  const { data: fetchedDetail } = useCatalogItemDetail(item.content_id, libraryId);
  const { data: fetchedBook } = useCatalogItemDetail(item.work_id, libraryId);
  // A detail query keeps its previous data while another book loads. Resuming then would start
  // the new book with the files of the last one.
  const detail =
    fetchedDetail?.type === "audiobook" && fetchedDetail.content_id === item.content_id
      ? fetchedDetail
      : undefined;
  const files = useMemo(
    () => (detail ? audiobookFilesFromVersions(detail.versions) : []),
    [detail],
  );
  // Built on each render so its labels follow the interface language.
  const chapters = buildChapterList(files);

  const reading = item.type === "ebook";
  const progress =
    detail?.user_data && "position_seconds" in detail.user_data ? detail.user_data : undefined;
  const active = playback?.active?.contentId === item.content_id ? playback.active : undefined;
  const position = active?.currentTime ?? progress?.position_seconds ?? item.position_seconds ?? 0;
  const duration =
    detail?.audiobook?.total_duration_seconds ||
    totalAudiobookDuration(files) ||
    item.duration_seconds ||
    0;
  const chapter = chapters.length > 0 ? findChapterAt(chapters, position) : null;

  const resume = (event: MouseEvent<HTMLAnchorElement>) => {
    if (active) {
      event.preventDefault();
      playback?.toggleActivePlayback();
      return;
    }
    // Without files yet, the link opens the book's page, which starts it.
    if (files.length === 0 || !playback) return;
    event.preventDefault();
    playback.startPlayback({
      contentId: item.content_id,
      title: item.title,
      author: item.authors?.length ? joinList(item.authors) : undefined,
      narrator: namesOf(detail?.audiobook?.narrators),
      posterUrl: item.poster_url,
      posterThumbhash: item.poster_thumbhash,
      files,
      initialPositionSeconds: Math.max(position, 0),
    });
  };

  let label = t(reading ? "web.books.home.continueReading" : "web.books.home.continueListening");
  if (active?.playing) label = t("web.audiobooks.hero.pause");
  let icon = <Play className="size-4 fill-current" />;
  if (reading) icon = <BookOpen className="size-4" />;
  else if (active?.playing) icon = <Pause className="size-4 fill-current" />;

  return (
    <>
      <div className="mt-5 max-w-xl">
        <ProgressBar percent={percentOf(position, duration)} className="h-1.5" />
        <p className="text-foreground/80 mt-2.5 flex flex-wrap gap-x-4 gap-y-0.5 text-sm">
          {chapter ? (
            <span>
              {t("web.audiobooks.hero.chapterPosition", {
                index: chapter.index,
                total: chapters.length,
              })}
            </span>
          ) : null}
          <span className="text-foreground font-semibold">
            {leftOf(t, item, position, duration)}
          </span>
        </p>
      </div>
      <div className="mt-5 flex flex-col gap-2.5 sm:flex-row sm:flex-wrap">
        <Link
          to={buildMediaPlayHref({
            contentId: item.content_id,
            type: item.type,
            libraryId,
            workId: item.work_id,
          })}
          onClick={resume}
          className="pill pill-primary"
        >
          {icon}
          {label}
        </Link>
        <SecondButton
          item={item}
          book={fetchedBook?.content_id === item.work_id ? fetchedBook : undefined}
          libraryId={libraryId}
        />
      </div>
    </>
  );
}

function namesOf(people: Array<{ name?: string }> | undefined): string | undefined {
  const names = (people ?? []).flatMap((person) => person.name?.trim() || []);
  return names.length > 0 ? joinList(names) : undefined;
}

/** Opens the book's other format, which has a place of its own; the book's page if it has none. */
export function SecondButton({
  item,
  book,
  libraryId,
}: {
  item: BookItem;
  book?: ItemDetail;
  libraryId: number;
}) {
  const t = useT();
  const other = item.type === "ebook" ? "audiobook" : "ebook";
  const editionId = book?.book?.play_content_ids[other];
  if (!book || !editionId) {
    const target = cardTarget(item);
    return (
      <ViewTransitionLink
        to={buildItemHref({ contentId: target.contentId, libraryId })}
        itemType={target.type}
        className="pill pill-glass"
      >
        <Info className="size-4" />
        {t("web.books.home.bookDetails")}
      </ViewTransitionLink>
    );
  }
  const begun = book.book?.editions.some(
    (edition) => edition.content_id === editionId && (edition.progress_ratio ?? 0) > 0,
  );
  let label = t("web.books.home.openAudiobook");
  if (other === "ebook") {
    label = t(begun ? "web.books.home.continueReading" : "web.books.home.openEbook");
  } else if (begun) {
    label = t("web.books.home.continueListening");
  }
  return (
    <Link
      to={buildMediaPlayHref({
        contentId: editionId,
        type: other,
        libraryId,
        workId: book.content_id,
      })}
      className="pill pill-glass"
    >
      {other === "ebook" ? (
        <BookOpen className="size-4" />
      ) : (
        <Play className="size-4 fill-current" />
      )}
      {label}
    </Link>
  );
}

function OtherBooks({
  books,
  libraryId,
  format,
}: {
  books: BookItem[];
  libraryId: number;
  format?: BookFormat;
}) {
  const t = useT();
  const [all, setAll] = useState(false);
  const shown = all ? books : books.slice(0, OTHERS_SHOWN);
  return (
    <div className="xl:bg-surface self-stretch rounded-3xl xl:p-5">
      <h2 className="mb-1 text-lg font-bold tracking-tight">
        {t("web.books.home.moreInProgress")}
      </h2>
      <ul className="divide-border/60 grid grid-cols-[repeat(auto-fill,minmax(min(18rem,100%),1fr))] gap-x-8 max-sm:divide-y xl:grid-cols-1 xl:divide-y">
        {shown.map((item) => (
          <OtherBook key={item.content_id} item={item} libraryId={libraryId} />
        ))}
      </ul>
      {books.length > shown.length ? (
        <button
          type="button"
          onClick={() => setAll(true)}
          className="text-muted-foreground hover:text-foreground mt-1 min-h-11 text-sm font-semibold transition-colors"
        >
          {t("web.books.home.showMore")}
        </button>
      ) : null}
      {all && books.length >= OTHERS_SENT ? (
        <Link
          to={`/library/${libraryId}?${new URLSearchParams({
            tab: "library",
            ...(format && { format }),
            "groups[0][rules][0][field]": "in_progress",
            "groups[0][rules][0][op]": "is",
            "groups[0][rules][0][value]": "true",
          }).toString()}`}
          className="text-muted-foreground hover:text-foreground mt-1 inline-flex min-h-11 items-center text-sm font-semibold transition-colors"
        >
          {t("web.books.home.viewAll")}
        </Link>
      ) : null}
    </div>
  );
}

function OtherBook({ item, libraryId }: { item: BookItem; libraryId: number }) {
  const t = useT();
  const rowRef = useRef<HTMLLIElement>(null);
  const target = cardTarget(item);
  const reading = item.type === "ebook";
  return (
    <li
      ref={rowRef}
      className="group/card media-card-longpress relative grid min-h-24 grid-cols-[minmax(0,1fr)_auto_auto] items-center gap-1 py-2"
    >
      <ViewTransitionLink
        to={buildItemHref({ contentId: target.contentId, libraryId })}
        itemType={target.type}
        className="grid min-w-0 grid-cols-[4.5rem_minmax(0,1fr)] items-center gap-3.5 rounded-lg"
      >
        <span className="flex justify-center">
          <BookCover item={item} className="[--cover:4.5rem]" />
        </span>
        <span className="grid min-w-0 gap-1">
          <span className="line-clamp-2 text-sm leading-snug font-bold">{item.title}</span>
          <span className="text-muted-foreground text-xs">
            {leftOf(t, item, item.position_seconds, item.duration_seconds)}
          </span>
          <ProgressBar
            percent={percentOf(item.position_seconds, item.duration_seconds)}
            className="mt-0.5 h-1"
          />
        </span>
      </ViewTransitionLink>
      <ViewTransitionLink
        to={buildMediaPlayHref({
          contentId: item.content_id,
          type: item.type,
          libraryId,
          workId: item.work_id,
        })}
        aria-label={t(
          reading ? "web.home.continueWatching.readTitle" : "web.home.continueWatching.playTitle",
          { title: item.title },
        )}
        className="bg-foreground/10 hover:bg-foreground/20 grid size-11 place-items-center rounded-full transition-colors"
      >
        {reading ? (
          <BookOpen className="size-4" />
        ) : (
          // eslint-disable-next-line silo/no-physical-direction -- centres the play triangle, which doesn't mirror
          <Play className="ml-0.5 size-4 fill-current" />
        )}
      </ViewTransitionLink>
      <div className="relative size-9">
        <MediaItemMenu
          contentId={item.content_id}
          workId={item.work_id}
          mediaType={item.type}
          libraryId={libraryId}
          userState={item.user_state}
          showFavoriteShortcut={false}
          dismissAction={homeDismissalForCard(item)}
          hasPartialProgress
          hasResumePosition={(item.position_seconds ?? 0) > 0}
          longPressRef={rowRef}
          itemTitle={item.title}
        />
      </div>
    </li>
  );
}
