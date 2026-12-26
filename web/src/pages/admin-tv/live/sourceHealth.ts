/**
 * What an administrator has to act on of a channel source or a guide source:
 * refreshes that keep failing, one that is held, listings a refresh lost.
 */
import type { AdminTvGuideSource, AdminTvSource } from "@/api/v2/adminTvLive";
import type { Translate } from "@/i18n";
import { formatDateTime } from "@/lib/datetime";
import { pathInText } from "@/lib/pathInText";

import { FAILURE_TEXT, STATUS_TEXT } from "./liveText";

export type AnySource = AdminTvSource | AdminTvGuideSource;
export type SourceAttention = "failing" | "held" | "lost";

/** Lost listings worth a notice: a guide drops a few channels in any week. */
const LOST_SHARE = 0.05;
const LOST_LEAST = 5;

/** How many channels a guide's last refresh left without the listings they had; 0 for a channel source. */
export const lostListings = (source: AnySource) =>
  "channels_lost" in source ? (source.channels_lost ?? 0) : 0;

/**
 * Why a source needs its administrator, if it does. One failure does not
 * count while the server tries again by itself; a source that is off is not
 * read, so nothing of it does.
 */
export function sourceAttention(source: AnySource): SourceAttention | undefined {
  if (!source.enabled) return undefined;
  if (source.status === "held") return "held";
  if (source.status === "failed")
    return (source.consecutive_failures ?? 2) >= 2 || !source.next_retry_at ? "failing" : undefined;
  const lost = lostListings(source);
  return lost >= LOST_LEAST && lost >= source.channel_count * LOST_SHARE ? "lost" : undefined;
}

export const sourceDate = (at: string) =>
  formatDateTime(at, { dateStyle: "medium", seconds: false });

/**
 * Why a source's last refresh failed, in words, and what to do where it is
 * known: undefined unless its status is failed. A missing file is named, with
 * the folder it is looked for in; an address never is.
 */
export function failureReason(
  t: Translate,
  source: Pick<AnySource, "status" | "status_code" | "missing_file">,
  importDir: string | undefined,
): string | undefined {
  const code = source.status_code;
  if (source.status !== "failed" || !code) return undefined;
  if (code === "shrank" || code === "rekeyed" || code === "expired") return undefined;
  if (source.missing_file) {
    const file = pathInText(source.missing_file);
    // The settings that name the folder may not be read yet: the file is named all the same.
    const missing = importDir
      ? t("web.admin.tv.live.failure.fileMissing", { file, folder: pathInText(importDir) })
      : t("web.admin.tv.live.failure.fileNotFoundTest", { file });
    return `${missing} ${t("web.admin.tv.live.failure.fileMissingFix")}`;
  }
  return t(FAILURE_TEXT[code]);
}

/** A source's state, by how long it has failed when it does. */
export function sourceStateText(t: Translate, source: AnySource): string {
  return source.status === "failed" &&
    source.failing_since &&
    (source.consecutive_failures ?? 0) > 1
    ? t("web.admin.tv.live.failing.since", { when: sourceDate(source.failing_since) })
    : t(STATUS_TEXT[source.status]);
}

/**
 * What to say of channels no guide covers. A guide source that keeps failing,
 * or holds a refresh, comes first: the listings may be in what it cannot
 * bring. One that was never read, or channels that changed since (`due`), are
 * worth a refresh. Otherwise the guide was read, and does not have them.
 */
export function guideAdvice(
  guides: readonly AdminTvGuideSource[],
  due: boolean,
): "behind" | "read" | { trouble: AdminTvGuideSource } {
  const trouble = guides.find((guide) =>
    ["failing", "held"].includes(sourceAttention(guide) ?? ""),
  );
  if (trouble) return { trouble };
  // A try that failed is not a read.
  const read = (guide: AdminTvGuideSource) => guide.status === "ok" || !!guide.last_success_at;
  return due || !guides.every(read) ? "behind" : "read";
}

/**
 * Whether a source that is off listed its channels after a guide was last
 * read. The server asks for a guide read when a source that is on brings new
 * channels, and not for one that is off; the guide does match them when it is
 * read. Both times are the server's.
 */
export const unseenByGuide = (source: AdminTvSource, guides: readonly AdminTvGuideSource[]) =>
  !source.enabled &&
  guides.some((guide) => (source.last_success_at ?? "") > (guide.last_success_at ?? ""));

/**
 * A source as its status is told: the row of the list, which is read again
 * all the time, once a refresh has finished since the page read its own. A
 * row from before an edit made here is not newer, whatever it says.
 */
export function latestHealth<S extends AnySource>(source: S, rows: readonly S[] | undefined): S {
  const listed = rows?.find((row) => row.id === source.id);
  return listed &&
    listed.updated_at >= source.updated_at &&
    (listed.last_refresh_at ?? "") > (source.last_refresh_at ?? "")
    ? listed
    : source;
}
