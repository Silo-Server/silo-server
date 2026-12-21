/// <reference types="@webgpu/types" />
import type { EnginePlaneFrame } from "./protocol";

/**
 * Submit all three planes in one mapped upload. A 4K Main 10 picture is
 * almost 24 MiB. Keep at most two buffers and never wait on the GPU on
 * the presentation thread. A busy mapping falls back to writeTexture.
 */
export class PlaneUpload {
  private buffers: GPUBuffer[] = [];
  private pending?: GPUBuffer;

  encode(
    device: GPUDevice,
    encoder: GPUCommandEncoder,
    planes: EnginePlaneFrame,
    textures: readonly GPUTexture[],
  ): boolean {
    if (planes.strides.some((stride) => stride % 256 !== 0)) return false;
    const size = planes.offsets[2] + planes.strides[2] * planes.chromaHeight;
    let buffer = this.buffers.find((b) => b.mapState === "mapped");
    if (!buffer) {
      if (this.buffers.length === 2) return false;
      buffer = device.createBuffer({
        size,
        usage: GPUBufferUsage.MAP_WRITE | GPUBufferUsage.COPY_SRC,
        mappedAtCreation: true,
      });
      this.buffers.push(buffer);
    }
    // The pool can return a larger array. Exclude spare bytes and SAO data.
    new Uint8Array(buffer.getMappedRange()).set(new Uint8Array(planes.buffer, 0, size));
    buffer.unmap();
    for (const [i, texture] of textures.entries()) {
      encoder.copyBufferToTexture(
        { buffer, offset: planes.offsets[i]!, bytesPerRow: planes.strides[i]! },
        { texture },
        [texture.width, texture.height],
      );
    }
    this.pending = buffer;
    return true;
  }

  afterSubmit(): void {
    const buffer = this.pending;
    if (!buffer) return;
    this.pending = undefined;
    // Destroying the presenter or losing the device rejects pending maps.
    void buffer.mapAsync(GPUMapMode.WRITE).catch(() => {});
  }

  destroy(): void {
    for (const buffer of this.buffers) buffer.destroy();
    this.buffers = [];
    this.pending = undefined;
  }
}
