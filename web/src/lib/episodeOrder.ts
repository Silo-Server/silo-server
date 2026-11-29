import type { CustomSeasons, EpisodeOrderFileFit } from "@/hooks/queries/episodeOrder";
import type { Translate } from "@/i18n";

/** A provider that numbers a series' episodes. */
export type Provider = "tvdb" | "tmdb";

/**
 * The order a series' file names follow: a provider's default order, or
 * "order" for the order the series follows itself (one with an order ID).
 */
export type FileOrder = Provider | "order";

/** How the series' files fit an order: a custom-seasons read carries these. */
export type FileFits = Pick<
  CustomSeasons,
  "file_count" | "matched_files" | "unmatched_files" | "file_order_fits"
>;

/** The providers that can number a series' episodes, in picker order. */
export const PROVIDERS: Provider[] = ["tvdb", "tmdb"];

/** The provider a series falls back to when the other has no episodes. */
export const otherProvider = (p: Provider): Provider => (p === "tvdb" ? "tmdb" : "tvdb");

/** Reads a stored provider value; anything but "tmdb" is TVDB. */
export const asProvider = (v: string | undefined): Provider => (v === "tmdb" ? "tmdb" : "tvdb");

// Provider names are brands, the same in every language.
const PROVIDER_LABELS: Record<string, string | undefined> = { tvdb: "TVDB", tmdb: "TMDB" };

/** A provider's brand name: TVDB, TMDB. */
export function providerLabel(provider: string): string {
  return PROVIDER_LABELS[provider] ?? provider.toUpperCase();
}

/**
 * Names an episode order: TVDB aired order, TMDB default order, or a named
 * order such as TMDB “Story Arcs”.
 */
export function episodeOrderLabel(
  t: Translate,
  provider: string,
  orderId: string,
  orderName?: string,
): string {
  const label = providerLabel(provider);
  if (orderId) {
    return t("web.item.episodeOrder.namedOrder", { provider: label, order: orderName || orderId });
  }
  return t("web.item.episodeOrder.providerOrder", {
    provider: label,
    order: t(
      provider === "tvdb"
        ? "web.item.episodeOrder.airedOrder"
        : "web.item.episodeOrder.defaultOrder",
    ),
  });
}

/** Names the order a series' files are named in. */
export function fileOrderLabel(t: Translate, files: FileOrder): string {
  return t(
    files === "order"
      ? "web.item.episodeOrder.files.order"
      : files === "tvdb"
        ? "web.item.episodeOrder.files.tvdb"
        : "web.item.episodeOrder.files.tmdb",
  );
}

/** The file order a fit reads names in; empty is the order's own provider. */
const fitFiles = (fileOrder: string, structure: Provider): FileOrder =>
  fileOrder === "order" ? "order" : fileOrder ? asProvider(fileOrder) : structure;

/** How the files fit when their names follow files. */
export function fitOf(
  fits: FileFits | undefined,
  files: FileOrder,
  structure: Provider,
): EpisodeOrderFileFit | undefined {
  return fits?.file_order_fits.find((fit) => fitFiles(fit.file_order, structure) === files);
}

/** The file order that places the most files, when it beats the chosen one. */
export function suggestedFiles(
  fits: FileFits | undefined,
  files: FileOrder,
  structure: Provider,
): FileOrder | undefined {
  if (!fits || fits.file_count === 0) return undefined;
  let best: { files: FileOrder; matched: number } | undefined;
  for (const fit of fits.file_order_fits) {
    if (!best || fit.matched_files > best.matched)
      best = { files: fitFiles(fit.file_order, structure), matched: fit.matched_files };
  }
  if (!best || best.files === files || best.matched <= fits.matched_files) return undefined;
  return best.files;
}

/**
 * The file order whose file titles agree with the most episodes, when any
 * file carries a title; preferred is kept on a tie. Numbers alone can fit an
 * order the files are not named in, titles tell them apart.
 */
export function bestTitledFiles(
  fits: FileFits | undefined,
  preferred: FileOrder,
  structure: Provider,
): FileOrder | undefined {
  let best: { files: FileOrder; matches: number } | undefined;
  for (const fit of fits?.file_order_fits ?? []) {
    const files = fitFiles(fit.file_order, structure);
    if (
      fit.title_matches > 0 &&
      (!best ||
        fit.title_matches > best.matches ||
        (fit.title_matches === best.matches && files === preferred))
    )
      best = { files, matches: fit.title_matches };
  }
  return best?.files;
}
