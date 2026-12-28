import { TV_LOGO_MAX_BYTES } from "@/api/v2/adminTv";

/** What a save does to the channel's logo: nothing, a new image, or none. */
export type LogoDraft =
  | { kind: "keep" }
  | { kind: "upload"; file: File; url: string }
  | { kind: "remove" };

export const KEEP_LOGO: LogoDraft = { kind: "keep" };

/** The image a logo draft shows: the chosen file, the stored logo, or none. */
export function logoPreviewUrl(draft: LogoDraft, stored: string | undefined): string | undefined {
  if (draft.kind === "upload") return draft.url || undefined;
  return draft.kind === "remove" ? undefined : stored;
}

/** Whether the chosen file is one the server would refuse for its size. */
export const logoTooLarge = (draft: LogoDraft) =>
  draft.kind === "upload" && draft.file.size > TV_LOGO_MAX_BYTES;

/** The path names the artwork's revision; the signature after it can change on any read. */
const artwork = (url: string | undefined) => url?.split("?")[0];
export const sameArtwork = (a: string | undefined, b: string | undefined) =>
  artwork(a) === artwork(b);

/**
 * A logo draft after the channel was read again, as `rebase` carries a form's
 * fields: a chosen image or a removal stays, and would replace a logo changed
 * meanwhile; a removal of a logo already gone is done.
 */
export function rebaseLogo(
  draft: LogoDraft,
  previous: string | undefined,
  latest: string | undefined,
): { next: LogoDraft; updated: boolean; kept: boolean; overwrites: boolean } {
  const moved = !sameArtwork(previous, latest);
  const next = draft.kind === "remove" && !latest ? KEEP_LOGO : draft;
  const kept = next.kind !== "keep";
  return { next, updated: draft.kind === "keep" && moved, kept, overwrites: kept && moved };
}

/** What a save sends for a logo draft: nothing to keep the logo. */
export const logoWrite = (draft: LogoDraft): { logo?: Blob | "remove" } =>
  draft.kind === "keep" ? {} : { logo: draft.kind === "upload" ? draft.file : "remove" };
