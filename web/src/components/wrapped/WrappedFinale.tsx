import { useEffect, useState } from "react";
import { Download, Share2 } from "lucide-react";
import { useMediaQuery } from "@/hooks/useMediaQuery";
import { numberText, useT } from "@/i18n";
import { renderCard, type CardText, type CardTotals } from "./wrappedCard";
import { duration, monthName } from "./wrappedFormat";
import "./wrappedFinale.css";

interface ImageFile {
  file: File;
  url: string;
  portrait: boolean;
}

export function WrappedFinale(totals: CardTotals) {
  const t = useT();
  const portrait = useMediaQuery("(max-width: 700px)");
  const max = Math.max(...totals.months);
  const peak =
    max > 0
      ? t("web.wrapped.peakMonth", {
          month: monthName(totals.months.indexOf(max)),
          duration: duration(max),
        })
      : "";
  const styleLine =
    totals.watchingStyle && t("web.wrapped.style.card", { style: totals.watchingStyle });
  const brand = t("web.wrapped.title");
  const yearLabel = numberText(totals.year);
  const { movies, episodes, activity, record } = totals.stats;
  const description = [
    brand,
    yearLabel,
    totals.heading,
    totals.runtime,
    totals.estimate,
    styleLine,
    peak,
    ...[movies, episodes, activity, record].map(
      (stat) => stat && [stat.label, stat.value].join(" "),
    ),
  ]
    .filter(Boolean)
    .join(" · ");
  const card = { ...totals, brand, yearLabel, peak, styleLine };
  // A different recap or language must never reuse the previous download.
  return (
    <ExportCard
      key={JSON.stringify(card)}
      card={card}
      portrait={portrait}
      description={description}
    />
  );
}

function ExportCard({
  card,
  portrait,
  description,
}: {
  card: CardText;
  portrait: boolean;
  description: string;
}) {
  const t = useT();
  const [snapshot] = useState(card);
  const [image, setImage] = useState<ImageFile | null>();
  const [shareFailed, setShareFailed] = useState(false);

  // Prepare the file before the gesture. The native share sheet needs a
  // direct click, and the preview, download and share use the same bytes.
  useEffect(() => {
    let cancelled = false;
    renderCard(snapshot, portrait)
      .then((file) => {
        if (cancelled) return;
        setImage({ url: URL.createObjectURL(file), file, portrait });
      })
      .catch(() => {
        if (!cancelled) setImage(null);
      });
    return () => {
      cancelled = true;
    };
  }, [snapshot, portrait]);

  // Keep the download and keyboard focus usable during a resize. Release
  // the previous URL only after the replacement is on screen.
  useEffect(() => {
    if (image) return () => URL.revokeObjectURL(image.url);
  }, [image]);

  async function share(file: File) {
    setShareFailed(false);
    try {
      await navigator.share({ files: [file] });
    } catch (error) {
      if (!(error instanceof DOMException && error.name === "AbortError")) setShareFailed(true);
    }
  }
  const canShare =
    image && typeof navigator.share === "function" && navigator.canShare?.({ files: [image.file] });
  return (
    <div className="wr-finale">
      {image ? (
        <img
          src={image.url}
          alt={description}
          width={image.portrait ? 1080 : 2000}
          height={image.portrait ? 1350 : 1125}
        />
      ) : (
        <p>{description}</p>
      )}
      <div className="wr-export">
        <div>
          <h2>{t("web.wrapped.finale")}</h2>
          {image ? (
            <p>{t(card.styleLine ? "web.wrapped.style.cardPrivacy" : "web.wrapped.cardPrivacy")}</p>
          ) : (
            <p role="status">{image === null ? t("web.wrapped.cardError") : t("web.ui.loading")}</p>
          )}
          {shareFailed && <p role="alert">{t("web.wrapped.shareError")}</p>}
        </div>
        {image && (
          <div className="wr-export-actions">
            <a href={image.url} download={image.file.name}>
              <Download aria-hidden />
              {t("web.wrapped.saveCard")}
            </a>
            {canShare && (
              <button type="button" onClick={() => void share(image.file)}>
                <Share2 aria-hidden />
                {t("web.wrapped.shareCard")}
              </button>
            )}
          </div>
        )}
      </div>
    </div>
  );
}
