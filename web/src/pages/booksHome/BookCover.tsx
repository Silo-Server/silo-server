import MediaCardArtwork from "@/components/MediaCardArtwork";
import { hasSquareCover } from "@/lib/books";
import { cn } from "@/lib/utils";
import type { BookItem } from "@/hooks/queries/booksHome";

interface BookCoverProps {
  item: BookItem;
  /** Its height as a class that sets --cover, such as "[--cover:7rem]". The width follows the cover. */
  className?: string;
  /** Text for the picture when nothing beside it names the book. */
  alt?: string;
  priority?: boolean;
}

/** A book's cover in its own shape: audiobooks are sold with square covers, ebooks with upright ones. */
export default function BookCover({ item, className, alt = "", priority }: BookCoverProps) {
  const square = hasSquareCover(item);
  return (
    <span
      className={cn(
        "ring-foreground/10 block shrink-0 overflow-hidden rounded-md ring-1",
        square ? "w-(--cover)" : "w-[calc(var(--cover)*2/3)]",
        className,
      )}
    >
      <MediaCardArtwork
        src={item.poster_url}
        alt={alt}
        mediaType={item.type}
        thumbhash={item.poster_thumbhash}
        square={square}
        scrim="none"
        lazy={!priority}
        priority={priority}
      />
    </span>
  );
}
