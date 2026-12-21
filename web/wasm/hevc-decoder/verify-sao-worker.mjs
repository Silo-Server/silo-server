import { ALL_FORMATS, BufferSource, EncodedPacketSink, Input } from "mediabunny";
import { createSAOFilter } from "../../src/player/engine/hevcSao";
import { openSoftwareHEVC, terminateHEVCThreads } from "../../src/player/engine/softwareHEVC";
import { PlaneUpload } from "../../src/player/engine/planeUpload";
import { planePool } from "../../src/player/engine/planeCopy";
import { isSoftwareAdapter } from "../../src/player/engine/gpuAdapter";

async function check(device, name) {
  const expected = await (await fetch("/" + name + ".sha")).json();
  const input = new Input({
    formats: ALL_FORMATS,
    source: new BufferSource(await (await fetch("/" + name + ".mp4")).arrayBuffer()),
  });
  const [track] = await input.getVideoTracks();
  const config = await track.getDecoderConfig();
  const width = 3840,
    height = 2160,
    bytes = name === "main10" ? 2 : 1;
  const decoder = await openSoftwareHEVC({
    width,
    height,
    description: new Uint8Array(config.description),
    threaded: true,
    hevcGPU: "sao",
    transfer: "sdr",
  });
  const filter = await createSAOFilter(device);
  const textures = [0, 1, 2].map((c) =>
    device.createTexture({
      size: c ? [width / 2, height / 2] : [width, height],
      format: bytes === 1 ? "r8uint" : "r16uint",
      usage: GPUTextureUsage.TEXTURE_BINDING | GPUTextureUsage.COPY_DST | GPUTextureUsage.COPY_SRC,
    }),
  );
  const upload = new PlaneUpload();
  const data = new Uint8Array((width * height * bytes * 3) / 2);
  let dst;
  let frames = 0,
    deferred = 0,
    active = 0;
  async function compare(pictures) {
    for (const { planes: p } of pictures) {
      if (Math.abs(p.timestamp - frames / 30) > 0.000001)
        throw new Error("Unexpected PTS at " + frames);
      const enc = device.createCommandEncoder();
      if (!upload.encode(device, enc, p, textures)) throw new Error("Expected a mapped upload");
      if (p.sao) {
        deferred++;
        if (p.sao.params.some((n, i) => i & 1 && n)) active++;
      }
      const output = p.sao ? filter.encode(enc, textures, p.sao, p.bitDepth) : textures;
      dst ??= device.createBuffer({
        size: p.offsets[2] + p.strides[2] * p.chromaHeight,
        usage: GPUBufferUsage.MAP_READ | GPUBufferUsage.COPY_DST,
      });
      for (const [c, texture] of output.entries()) {
        enc.copyTextureToBuffer(
          { texture },
          { buffer: dst, offset: p.offsets[c], bytesPerRow: p.strides[c] },
          [texture.width, texture.height],
        );
      }
      device.queue.submit([enc.finish()]);
      upload.afterSubmit();
      // Only this check reads frames back. Native frame hashes omit padded bytes.
      await dst.mapAsync(GPUMapMode.READ);
      const gpu = new Uint8Array(dst.getMappedRange());
      let next = 0;
      for (const [c, texture] of output.entries()) {
        const length = texture.width * bytes;
        for (let y = 0; y < texture.height; y++) {
          const start = p.offsets[c] + y * p.strides[c];
          data.set(gpu.subarray(start, start + length), next);
          next += length;
        }
      }
      dst.unmap();
      const hash = new Uint8Array(await crypto.subtle.digest("SHA-256", data));
      if (hash.toHex() !== expected[frames]) throw new Error(name + " mismatch at frame " + frames);
      frames++;
      planePool.push(p.buffer);
    }
  }
  try {
    for await (const pkt of new EncodedPacketSink(track).packets()) {
      await compare(
        decoder.decode(pkt.data, Math.round(pkt.timestamp * 1e6), Math.round(pkt.duration * 1e6)),
      );
    }
    await compare(decoder.flush());
    if (frames !== expected.length || !active || deferred === frames)
      throw new Error("Missing mixed GPU and CPU coverage");
    return name + " " + frames + " frames matched, " + deferred + " GPU";
  } finally {
    decoder.close();
    input.dispose();
    filter.destroy();
    upload.destroy();
    dst?.destroy();
    textures.forEach((t) => t.destroy());
  }
}

try {
  // A GPU process starting up can return null on its first request.
  const adapter =
    (await navigator.gpu?.requestAdapter()) ?? (await navigator.gpu?.requestAdapter());
  if (!adapter || isSoftwareAdapter(adapter)) throw new Error("Hardware WebGPU unavailable");
  const device = await adapter.requestDevice();
  device.pushErrorScope("validation");
  const a = await check(device, "main");
  const b = await check(device, "main10");
  const error = await device.popErrorScope();
  if (error) throw error;
  device.destroy();
  self.postMessage("PASS " + a + ", " + b);
} catch (error) {
  self.postMessage("FAIL " + error);
} finally {
  terminateHEVCThreads();
}
