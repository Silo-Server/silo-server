import { useMemo, useState, type ReactNode } from "react";
import {
  BookOpen,
  Check,
  Download,
  FolderPlus,
  Headphones,
  Pause,
  Play,
  RotateCcw,
} from "lucide-react";

import type { BookDetail, BookEdition, FileVersion, ItemDetail } from "@/api/types";
import AddToCollectionDialog from "@/components/AddToCollectionDialog";
import DownloadVersionPicker from "@/components/DownloadVersionPicker";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import { Button } from "@/components/ui/button";
import { useWatchedStateMutation } from "@/hooks/queries/items";
import { useAuth } from "@/hooks/useAuth";
import { numberText, useAppLanguage, useT, type Translate } from "@/i18n";
import { buildChapterList, findChapterAt } from "@/lib/audiobooks/chapters";
import { formatListeningTimeLeft } from "@/lib/audiobooks/duration";
import { playerFilesOf } from "@/lib/books";
import { buildMediaPlayHref } from "@/lib/mediaNavigation";
import { isReaderSupportedFile } from "@/reader/FoliateBookReader";

import type { BookPlayer } from "../useBookPlayer";
import { getWatchedActionLabel } from "../watchedState";
import { ebookFileLine, partWayPercent } from "./bookText";

function formatListened(t: Translate, totalSeconds: number): string {
  const h = Math.floor(totalSeconds / 3600);
  const m = Math.floor((totalSeconds % 3600) / 60);
  const s = Math.floor(totalSeconds % 60);
  if (h > 0) {
    return t("web.detail.duration.hoursMinutes", {
      hours: h,
      minutes: numberText(String(m).padStart(2, "0")),
    });
  }
  if (m > 0) {
    return t("web.detail.mediaInfo.durationMs", {
      minutes: m,
      seconds: numberText(String(s).padStart(2, "0")),
    });
  }
  return t("web.detail.mediaInfo.durationS", { seconds: s });
}

function canRead(edition: BookEdition): boolean {
  return edition.files.some((file) => isReaderSupportedFile(file));
}

/** The files of an edition as the download dialog lists them. */
function downloadsOf(edition: BookEdition): FileVersion[] {
  return edition.files.map((file) => ({
    file_id: Number(file.file_id),
    file_name: file.file_name,
    container: file.container,
    file_size: file.file_size,
    resolution: "",
    codec_video: "",
    codec_audio: "",
    hdr: false,
    duration: 0,
    bitrate: 0,
  }));
}

/**
 * The buttons under the cover. They belong to the selected edition, but for the one that goes on
 * in the book's other format and the collections, which hold the book.
 */
export default function BookActions({
  item,
  book,
  edition,
  player,
  libraryId,
  onSelect,
  menu,
}: {
  item: ItemDetail;
  book: BookDetail;
  edition: BookEdition;
  player: BookPlayer;
  libraryId?: number;
  onSelect: (edition: BookEdition) => void;
  /** The curator's menu, last in the row. */
  menu?: ReactNode;
}) {
  const t = useT();
  const { user } = useAuth();
  const [collectionsOpen, setCollectionsOpen] = useState(false);
  const [downloadOpen, setDownloadOpen] = useState(false);
  const downloads = useMemo(() => downloadsOf(edition), [edition]);
  const audio = edition.format === "audiobook";
  const playable = audio ? edition.files.length > 0 : canRead(edition);
  const downloadable = !audio && Boolean(user?.download_allowed) && edition.files.length > 0;
  const begun = audio && playable && (player.positionOf(edition) ?? 0) > 0;
  const readerHref = (id: string) =>
    buildMediaPlayHref({ contentId: id, type: "ebook", libraryId });

  let mainButton: ReactNode = null;
  if (playable) {
    mainButton = audio ? (
      <ListenButton edition={edition} player={player} />
    ) : (
      <Button asChild size="lg" className="w-full gap-2 rounded-full max-md:h-11">
        <ViewTransitionLink to={readerHref(edition.content_id)}>
          <BookOpen className="h-4 w-4 shrink-0" />
          <span className="truncate">
            {edition.progress_ratio
              ? t("web.detail.books.continueReading")
              : t("web.detail.books.read")}
          </span>
        </ViewTransitionLink>
      </Button>
    );
  } else if (downloadable) {
    mainButton = (
      <Button
        size="lg"
        className="w-full gap-2 rounded-full max-md:h-11"
        onClick={() => setDownloadOpen(true)}
      >
        <Download className="h-4 w-4 shrink-0" />
        <span className="truncate">{t("web.detail.actions.download")}</span>
      </Button>
    );
  }

  return (
    <div className="audiobook-detail-actions grid grid-cols-[minmax(0,1fr)] gap-3">
      {mainButton}
      <EditionProgress edition={edition} position={player.positionOf(edition)} />
      <OtherFormatButton
        book={book}
        edition={edition}
        player={player}
        readerHref={readerHref}
        onSelect={onSelect}
      />
      <div className="flex items-center gap-2">
        {begun ? (
          <Button
            variant="secondary"
            onClick={() => player.playAt(edition, 0)}
            className="min-w-0 flex-1 gap-2 rounded-full max-md:h-11"
          >
            <RotateCcw className="h-4 w-4 shrink-0" />
            <span className="truncate">{t("web.detail.audiobook.listenFromStart")}</span>
          </Button>
        ) : null}
        {audio ? null : <ReadMarkButton edition={edition} />}
        {downloadable && playable ? (
          <RoundButton
            label={t("web.detail.actions.download")}
            icon={<Download className="h-4 w-4" />}
            onClick={() => setDownloadOpen(true)}
          />
        ) : null}
        <RoundButton
          label={t("web.detail.actions.addToCollection")}
          hint={t("web.detail.audiobook.addToCollectionHint")}
          icon={<FolderPlus className="h-4 w-4" />}
          onClick={() => setCollectionsOpen(true)}
        />
        {menu}
      </div>
      <AddToCollectionDialog
        open={collectionsOpen}
        onOpenChange={setCollectionsOpen}
        mediaItemId={item.content_id}
        itemTitle={item.title}
      />
      <DownloadVersionPicker
        open={downloadOpen}
        onOpenChange={setDownloadOpen}
        versions={downloads}
        title={item.title}
        summaryBuilder={ebookFileLine}
      />
    </div>
  );
}

function RoundButton({
  label,
  hint = label,
  icon,
  onClick,
}: {
  label: string;
  hint?: string;
  icon: ReactNode;
  onClick: () => void;
}) {
  return (
    <Button
      variant="secondary"
      size="icon"
      className="shrink-0 rounded-full max-md:size-11"
      onClick={onClick}
      title={hint}
      aria-label={label}
    >
      {icon}
    </Button>
  );
}

function ListenButton({ edition, player }: { edition: BookEdition; player: BookPlayer }) {
  const t = useT();
  const language = useAppLanguage();
  const chapters = useMemo(
    () => buildChapterList(playerFilesOf(edition)),
    // eslint-disable-next-line react-hooks/exhaustive-deps -- untitled chapters get a translated number
    [edition, language],
  );
  const playing = player.isPlaying(edition);
  const saved = edition.position_seconds;
  const chapter = saved ? findChapterAt(chapters, saved) : null;
  let label = t("web.detail.audiobook.listen");
  if (playing) label = t("web.detail.audiobook.pause");
  else if (chapter && !player.isOpen(edition)) {
    label = t("web.detail.audiobook.resumeChapter", { chapter: chapter.label });
  } else if (saved || player.isOpen(edition)) label = t("web.detail.actions.resume");
  const Icon = playing ? Pause : Play;
  return (
    <Button
      onClick={() => player.toggle(edition)}
      size="lg"
      className="w-full gap-2 rounded-full max-md:h-11"
    >
      <Icon className="h-4 w-4 shrink-0 fill-current" />
      <span className="truncate">{label}</span>
    </Button>
  );
}

/** How far the profile is into the edition; nothing before it began. */
function EditionProgress({
  edition,
  position,
}: {
  edition: BookEdition;
  position: number | undefined;
}) {
  const t = useT();
  const audio = edition.format === "audiobook";
  const duration = edition.duration_seconds ?? 0;
  if (audio && position && duration > 0) {
    const percent = Math.min(100, Math.round((position / duration) * 100));
    return (
      <ProgressLine
        percent={percent}
        label={t("web.detail.audiobook.listenedProgress", {
          time: formatListened(t, position),
          percent,
        })}
        value={formatListeningTimeLeft(position, duration)}
      />
    );
  }
  if (audio) return null;
  if (edition.played) {
    return (
      <ProgressLine
        percent={100}
        done
        label={
          <span className="text-foreground inline-flex min-w-0 items-center gap-1.5 font-medium">
            <Check className="text-success size-3.5 shrink-0" aria-hidden="true" />
            <span className="truncate">{t("web.detail.manga.readStatus")}</span>
          </span>
        }
        value={t("web.detail.manga.percent", { percent: 100 })}
      />
    );
  }
  if (!edition.progress_ratio) return null;
  const percent = partWayPercent(edition.progress_ratio);
  return (
    <ProgressLine
      percent={percent}
      label={t("web.reader.toolbar.progress")}
      value={t("web.detail.manga.percent", { percent })}
    />
  );
}

function ProgressLine({
  percent,
  done = false,
  label,
  value,
}: {
  percent: number;
  done?: boolean;
  label: ReactNode;
  value: ReactNode;
}) {
  return (
    <div>
      <div className="bg-foreground/15 h-1.5 w-full overflow-hidden rounded-full">
        <div
          className={`${done ? "bg-success" : "bg-primary"} h-full rounded-full transition-[width]`}
          style={{ width: `${percent}%` }}
        />
      </div>
      <div className="mt-1.5 flex items-baseline justify-between gap-3 text-xs">
        <span className="text-muted-foreground truncate">{label}</span>
        <span className="text-foreground shrink-0 font-semibold tabular-nums">{value}</span>
      </div>
    </div>
  );
}

/** Goes on in the book's other format, where the profile left off there. */
function OtherFormatButton({
  book,
  edition,
  player,
  readerHref,
  onSelect,
}: {
  book: BookDetail;
  edition: BookEdition;
  player: BookPlayer;
  readerHref: (id: string) => string;
  onSelect: (edition: BookEdition) => void;
}) {
  const t = useT();
  const otherFormat = edition.format === "audiobook" ? "ebook" : "audiobook";
  const other = book.editions.find(
    ({ content_id: id }) => id === book.play_content_ids[otherFormat],
  );
  if (!other) return null;
  const className = "w-full gap-2 rounded-full max-md:h-11";

  if (other.format === "ebook") {
    if (!canRead(other)) return null;
    return (
      <Button asChild variant="outline" className={className}>
        <ViewTransitionLink to={readerHref(other.content_id)}>
          <BookOpen className="h-4 w-4 shrink-0" />
          <span className="truncate">
            {other.progress_ratio
              ? t("web.detail.books.readAt", { percent: partWayPercent(other.progress_ratio) })
              : t("web.detail.books.read")}
          </span>
        </ViewTransitionLink>
      </Button>
    );
  }

  if (other.files.length === 0) return null;
  const position = player.positionOf(other);
  const left = position ? formatListeningTimeLeft(position, other.duration_seconds) : null;
  let label = t("web.detail.audiobook.listen");
  if (player.isPlaying(other)) label = t("web.detail.audiobook.pause");
  else if (left) label = t("web.detail.books.listenLeft", { left });
  return (
    <Button
      variant="outline"
      className={className}
      onClick={() => {
        player.toggle(other);
        onSelect(other);
      }}
    >
      <Headphones className="h-4 w-4 shrink-0" />
      <span className="truncate">{label}</span>
    </Button>
  );
}

/** Marks the ebook itself: a mark on the book goes to the edition that was used last. */
function ReadMarkButton({ edition }: { edition: BookEdition }) {
  const item = {
    content_id: edition.content_id,
    type: "ebook",
    user_data: { played: edition.played },
  } as const;
  const mark = useWatchedStateMutation(item);
  return (
    <Button
      variant="secondary"
      className="min-w-0 flex-1 gap-2 rounded-full px-3 max-md:h-11"
      onClick={() => mark.mutate(!edition.played)}
      disabled={mark.isPending}
    >
      {edition.played ? (
        <RotateCcw className="h-4 w-4 shrink-0" />
      ) : (
        <Check className="h-4 w-4 shrink-0" />
      )}
      <span className="truncate">{getWatchedActionLabel(item)}</span>
    </Button>
  );
}
