import { withDeadline } from "./decoderProbe";
import type { PictureColor } from "./pictureColor";
import { WebGPURenderer, type PresenterEvents } from "./renderers";
import type { EngineTransfer, HEVCGPU } from "./source";

/**
 * Only ask the worker for raw pictures after testing their destination.
 * A late device owns a detached canvas until it can return the device.
 * Shader failure alone leaves filtering in FFmpeg on a working canvas.
 */
export async function tryHEVCPresenter(
  surface: HTMLElement,
  color: PictureColor,
  mode: HEVCGPU,
  events: PresenterEvents,
  transfer: EngineTransfer = "sdr",
  output: "sdr" | "hdr" = "sdr",
): Promise<WebGPURenderer | null> {
  if (!navigator.gpu) return null;
  let expired = false;
  let failed = false;
  let active = false;
  const canvas = document.createElement("canvas");
  canvas.width = canvas.height = 16;
  const connect = async () => {
    const gpu = await WebGPURenderer.create(
      canvas,
      transfer,
      color,
      {
        onFailure: (reason) => {
          failed = true;
          if (active) events.onFailure(reason);
        },
        onRestored: () => {
          if (active) events.onRestored();
        },
      },
      output,
    );
    if (!expired) return gpu;
    gpu.destroy();
    return null;
  };
  let gpu: WebGPURenderer | null = null;
  try {
    // SDR can fall back to the 2D canvas early. HDR has no other presenter,
    // so only the player's own start deadline bounds it.
    gpu =
      transfer === "sdr"
        ? await withDeadline(connect(), 500, () => {
            expired = true;
            return null;
          })
        : await connect();
    if (!gpu || failed || (output === "sdr" && !gpu.canComposite())) return null;
    if (mode === "sao") await gpu.prepareSAO().catch(() => {});
    if (failed) return null;
    const layer = gpu.element;
    // Discard the probe color before attaching the layer.
    layer.width = layer.height = 1;
    layer.style.cssText = "display:block;width:100%;height:100%";
    surface.appendChild(layer);
    active = true;
    return gpu;
  } catch {
    return null;
  } finally {
    if (!active) gpu?.destroy();
  }
}
