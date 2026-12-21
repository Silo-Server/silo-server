/// <reference types="@webgpu/types" />

/** A WebGPU texture can contain the right pixels even when the browser
 * displays transparent black. Test the actual handoff before using it. */
export function checkHEVCCanvas(
  device: GPUDevice,
  context: GPUCanvasContext,
  canvas: HTMLCanvasElement,
  bitmap?: BitmapOutput,
): boolean {
  const check = document.createElement("canvas");
  check.width = check.height = 1;
  const sample = check.getContext("2d", { willReadFrequently: true });
  if (!sample) return false;
  const commands = device.createCommandEncoder();
  commands
    .beginRenderPass({
      colorAttachments: [
        {
          view: context.getCurrentTexture().createView(),
          loadOp: "clear",
          storeOp: "store",
          clearValue: [0.3, 0.5, 0.8, 1],
        },
      ],
    })
    .end();
  device.queue.submit([commands.finish()]);
  bitmap?.present();
  sample.drawImage(canvas, 0, 0, 1, 1);
  const pixel = sample.getImageData(0, 0, 1, 1).data;
  return [77, 128, 204, 255].every((v, i) => Math.abs(pixel[i]! - v) <= 8);
}

export interface BitmapOutput {
  target: OffscreenCanvas;
  canvas: HTMLCanvasElement;
  context: GPUCanvasContext;
  present(): void;
}

/** Some Linux configurations can present an ImageBitmap but not a GPU
 * canvas directly. The bitmap renderer takes ownership without JS readback. */
export function tryBitmapOutput(device: GPUDevice, format: GPUTextureFormat): BitmapOutput | null {
  if (typeof OffscreenCanvas === "undefined") return null;
  const canvas = document.createElement("canvas");
  canvas.width = canvas.height = 16;
  const display = canvas.getContext("bitmaprenderer", { alpha: false });
  if (!display) return null;
  const target = new OffscreenCanvas(canvas.width, canvas.height);
  const context = target.getContext("webgpu");
  if (!context) return null;
  const output = {
    target,
    canvas,
    context,
    present() {
      const image = target.transferToImageBitmap();
      try {
        display.transferFromImageBitmap(image);
      } finally {
        image.close();
      }
    },
  };
  let ready = false;
  try {
    context.configure({ device, format, alphaMode: "opaque" });
    ready = checkHEVCCanvas(device, context, canvas, output);
    return ready ? output : null;
  } finally {
    if (!ready) context.unconfigure();
  }
}
