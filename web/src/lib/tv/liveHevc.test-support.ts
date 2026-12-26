import { vi } from "vitest";

const CHROME_MAC =
  "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Safari/537.36";

type Answer = Partial<MediaCapabilitiesInfo>;
export interface Browser {
  userAgent?: string;
  platform?: string;
  maxTouchPoints?: number;
  /** hls.js has a MediaSource to play through; without one the browser plays HLS itself. */
  mse?: boolean;
  /** Whether MediaSource, or the video element where there is none, takes a codec string. */
  takes?: (mime: string) => boolean;
  /** What Media Capabilities answers beside "yes to everything". */
  decodes?: (type: string, video: VideoConfiguration) => Answer | Promise<Answer>;
}

/** The browser of a test: Chrome on a Mac, which decodes everything it is asked about, unless told otherwise. */
export function browser({
  userAgent = CHROME_MAC,
  platform = "MacIntel",
  maxTouchPoints = 0,
  mse = true,
  takes = () => true,
  decodes = () => ({}),
}: Browser = {}) {
  vi.stubGlobal("navigator", {
    userAgent,
    platform,
    maxTouchPoints,
    mediaCapabilities: {
      decodingInfo: async ({ type, video }: MediaDecodingConfiguration) => ({
        supported: true,
        smooth: true,
        powerEfficient: true,
        ...(await decodes(type, video!)),
      }),
    },
  });
  vi.stubGlobal("MediaSource", mse ? { isTypeSupported: takes } : undefined);
  vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockImplementation((mime) =>
    !mse && (mime.includes("mpegurl") || takes(mime)) ? "probably" : "",
  );
}
