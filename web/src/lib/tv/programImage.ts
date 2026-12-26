import { PROGRAM_IMAGE_PATH } from "./imagePaths";

/** The widths the server keeps of a programme's image, in device pixels. */
export const PROGRAM_IMAGE_WIDTHS = [320, 640, 1280] as const;

/**
 * Whether the server itself serves the image, as a live channel's guide names
 * it for a programme. Such a URL takes the width the client draws it at, and
 * may answer 503 the first time while the server fetches the image.
 */
export function isProgramImage(url: string): boolean {
  return url.includes(PROGRAM_IMAGE_PATH);
}

/** A width of the image, and on its nth retry a new URL, so the browser does not answer it with an earlier try's failure. */
function sized(url: string, width: number, retry: number): string {
  const params = [`w=${width}`];
  if (retry > 0) params.push(`retry=${retry}`);
  return `${url}${url.includes("?") ? "&" : "?"}${params.join("&")}`;
}

/** The URL to draw a programme's image from where no `srcSet` applies: its middle width. */
export function programImageSrc(url: string, retry = 0): string {
  return isProgramImage(url) ? sized(url, PROGRAM_IMAGE_WIDTHS[1], retry) : url;
}

/** Every width the server keeps of a programme's image, for the browser to choose from by `sizes`. */
export function programImageSrcSet(url: string, retry = 0): string | undefined {
  if (!isProgramImage(url)) return undefined;
  return PROGRAM_IMAGE_WIDTHS.map((width) => `${sized(url, width, retry)} ${width}w`).join(", ");
}
