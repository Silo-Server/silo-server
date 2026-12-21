/** `work`, or `fallback()` once `ms` pass first. */
export function withDeadline<T>(work: Promise<T>, ms: number, fallback: () => T): Promise<T> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  const deadline = new Promise<T>((resolve) => {
    timer = setTimeout(() => resolve(fallback()), ms);
  });
  return Promise.race([work, deadline]).finally(() => clearTimeout(timer));
}

export async function supportsVideo(config: VideoDecoderConfig): Promise<boolean> {
  try {
    return (await VideoDecoder.isConfigSupported(config)).supported === true;
  } catch {
    return false;
  }
}

// The optional GPU query may have to contact a separate process. A late
// answer must not hold up a decoder the browser can start on its own.
const HARDWARE_PROBE_MS = 250;

/** Probe the stream's prepared configuration once per open. A preference
 * can narrow the supported set and never proves that hardware was used. */
export async function supportedVideoConfig(
  codec: string,
  config: VideoDecoderConfig,
): Promise<VideoDecoderConfig | null> {
  if (codec === "hevc") {
    const preferred: VideoDecoderConfig = { ...config, hardwareAcceleration: "prefer-hardware" };
    if (await withDeadline(supportsVideo(preferred), HARDWARE_PROBE_MS, () => false)) {
      return preferred;
    }
  }
  return (await supportsVideo(config)) ? config : null;
}
