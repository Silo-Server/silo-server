import type { AdminTrickplayFile, AdminTrickplayLibrary } from "@/hooks/queries/admin/trickplay";
import { t, type MessageKey } from "@/i18n";
import { formatFileSize } from "@/lib/mediaFormat";

/** Files a library has, and how many of them have seek previews. Files a
 * library that only imports sidecars is waiting on a sidecar for are not
 * work the server has left, so they count toward neither. */
export function libraryTrickplayProgress(library: AdminTrickplayLibrary) {
  const waiting = library.pending - (library.awaiting_sidecar ?? 0);
  const total = waiting + library.running + library.ready + library.unusable;
  return { total, ready: library.ready, done: waiting === 0 && library.running === 0 };
}

/** The badge's short text: "Previews 84%" while working, "Previews ready" once done. */
export function libraryTrickplayLabel(library: AdminTrickplayLibrary): string {
  const { total, ready, done } = libraryTrickplayProgress(library);
  if (total > 0 && done && library.unusable === 0)
    return t("web.admin.common.trickplay.badge.ready");
  return t("web.admin.common.trickplay.badge.percent", {
    percent: total === 0 ? 0 : Math.floor((ready * 100) / total),
  });
}

function countValues(count: number) {
  return { count, count_text: count };
}

/** The badge's tooltip: every count, then the storage the sheets take. */
export function libraryTrickplayDetail(library: AdminTrickplayLibrary): string {
  const awaiting = library.awaiting_sidecar ?? 0;
  const parts = [t("web.admin.common.trickplay.badge.readyCount", countValues(library.ready))];
  if (library.pending > awaiting)
    parts.push(
      t("web.admin.common.trickplay.badge.waitingCount", countValues(library.pending - awaiting)),
    );
  if (awaiting > 0)
    parts.push(t("web.admin.common.trickplay.badge.awaitingSidecarCount", countValues(awaiting)));
  if (library.running > 0)
    parts.push(t("web.admin.common.trickplay.badge.runningCount", countValues(library.running)));
  if (library.unusable > 0)
    parts.push(t("web.admin.common.trickplay.badge.failedCount", countValues(library.unusable)));
  if (library.trickplay_generate === false)
    parts.push(t("web.admin.common.trickplay.badge.sidecarsOnly"));
  parts.push(
    formatFileSize(library.sheet_bytes, {
      fallback: t("web.common.format.size.bytes", { size: 0 }),
    }),
  );
  return t("web.admin.common.trickplay.badge.detail", { details: parts.join(" · ") });
}

/** A file the status dialog lists: any state but missing, a file the scanner took out of the library. */
export type ListedTrickplayFile = AdminTrickplayFile & {
  state: Exclude<AdminTrickplayFile["state"], "missing">;
};

export function isListedTrickplayFile(file: AdminTrickplayFile): file is ListedTrickplayFile {
  return file.state !== "missing";
}

const STATE_LABELS: Record<ListedTrickplayFile["state"], MessageKey> = {
  off: "web.admin.common.trickplay.state.off",
  pending: "web.admin.common.trickplay.state.pending",
  running: "web.admin.common.trickplay.state.running",
  ready: "web.admin.common.trickplay.state.ready",
  unusable: "web.admin.common.trickplay.state.unusable",
};

const SIDECAR_STATUS_LABELS: Record<
  NonNullable<AdminTrickplayFile["sidecar_status"]>,
  MessageKey
> = {
  awaiting_sidecar: "web.admin.common.trickplay.sidecarStatus.awaiting_sidecar",
  sidecar_stale: "web.admin.common.trickplay.sidecarStatus.sidecar_stale",
  sidecar_invalid: "web.admin.common.trickplay.sidecarStatus.sidecar_invalid",
};

const SOURCE_LABELS: Record<NonNullable<AdminTrickplayFile["source"]>, MessageKey> = {
  generated: "web.admin.common.trickplay.source.generated",
  sidecar_trickplay: "web.admin.common.trickplay.source.sidecar_trickplay",
  sidecar_bif: "web.admin.common.trickplay.source.sidecar_bif",
};

export function trickplayStateLabel(file: ListedTrickplayFile): string {
  // FFmpeg can fail after a sidecar was refused. Parked files have no failures.
  if (file.state === "pending" && file.failures > 0) {
    return t("web.admin.common.trickplay.state.retrying", countValues(file.failures));
  }
  if (file.state === "pending" && file.sidecar_status) {
    return t(SIDECAR_STATUS_LABELS[file.sidecar_status]);
  }
  return t(STATE_LABELS[file.state]);
}

/** "720 previews · 300 px every 10 s · 2.1 MB · Generated", or the sidecar
 * refusal before any previews are published. */
export function trickplayFileSummary(file: AdminTrickplayFile): string {
  const reason =
    file.sidecar_status && (file.state !== "pending" || file.failures > 0)
      ? t(SIDECAR_STATUS_LABELS[file.sidecar_status])
      : "";
  if (!file.thumbnail_count) return reason;
  const parts = [t("web.admin.common.trickplay.file.previews", countValues(file.thumbnail_count))];
  if (file.thumbnail_width && file.interval_ms) {
    parts.push(
      t("web.admin.common.trickplay.file.sampling", {
        width: file.thumbnail_width,
        seconds: file.interval_ms / 1000,
      }),
    );
  }
  if (file.sheet_bytes) parts.push(formatFileSize(file.sheet_bytes));
  if (file.source) parts.push(t(SOURCE_LABELS[file.source]));
  if (reason) parts.push(reason);
  return parts.join(" · ");
}
