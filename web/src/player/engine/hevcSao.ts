/// <reference types="@webgpu/types" />

/** One pair of words per Y, Cb and Cr component of each coding tree unit,
 * in raster order. The decoder defers only uncropped non-reference pictures
 * with no internal filtering boundaries. */
export interface SAOData {
  ctuSize: number;
  params: Uint32Array<ArrayBuffer>;
}

type Textures = [GPUTexture, GPUTexture, GPUTexture];

export interface SAOFilter {
  /** Submit this frame before encoding another. The filter owns the returned
   * textures and reuses them until the input textures change. */
  encode(
    encoder: GPUCommandEncoder,
    planes: Readonly<Textures>,
    data: SAOData,
    bitDepth: number,
  ): Textures;
  destroy(): void;
}

// Sample adaptive offset (HEVC 8.7.3). Every neighbor is read from the
// deblocked picture before SAO, including those across a CTU boundary.
// Unsigned integer attachments retain all eight or ten bits for presentation.
const SHADER = /* wgsl */ `
struct Grid {
  columns: u32,
  log2Ctu: u32,
  depth: u32,
  reserved: u32,
  entries: array<vec2u>,
}
@group(0) @binding(0) var inputPlane: texture_2d<u32>;
@group(0) @binding(1) var<storage, read> grid: Grid;

struct Vertex {
  @builtin(position) position: vec4f,
  @location(0) @interpolate(flat) plane: u32,
}

@vertex fn vertexMain(@builtin(vertex_index) i: u32, @builtin(instance_index) plane: u32) -> Vertex {
  let corners = array(vec2f(-1,-1), vec2f(3,-1), vec2f(-1,3));
  return Vertex(vec4f(corners[i], 0, 1), plane);
}

@fragment fn fragmentMain(v: Vertex) -> @location(0) u32 {
  let p = vec2i(v.position.xy);
  let pixel = textureLoad(inputPlane, p, 0).x;
  let shift = grid.log2Ctu - select(1u, 0u, v.plane == 0u);
  let block = vec2u(p) >> vec2u(shift);
  let pair = grid.entries[(block.y * grid.columns + block.x) * 3u + v.plane];
  let mode = pair.x & 255u;
  let pos = (pair.x >> 8u) & 255u;
  var index: u32;
  if (mode == 1u) {
    // Four consecutive bands wrap at band 32.
    index = ((pixel >> (grid.depth - 5u)) - pos) & 31u;
    if (index >= 4u) { return pixel; }
  } else if (mode == 2u) {
    let steps = array(vec2i(1,0), vec2i(0,1), vec2i(1,1), vec2i(-1,1));
    let step = steps[pos & 3u];
    let margin = abs(step);
    let size = vec2i(textureDimensions(inputPlane));
    if (any(p < margin) || any(p + margin >= size)) { return pixel; }
    let left = textureLoad(inputPlane, p-step, 0).x;
    let right = textureLoad(inputPlane, p+step, 0).x;
    let edge = sign(i32(pixel) - i32(left)) + sign(i32(pixel) - i32(right));
    if (edge == 0) { return pixel; }
    // The four signed bytes correspond to edge scores -2, -1, +1, +2.
    index = u32(select(edge + 2, edge + 1, edge > 0));
  } else {
    return pixel;
  }
  let offset = extractBits(bitcast<i32>(pair.y), 8u * index, 8u);
  return u32(clamp(i32(pixel) + offset, 0, (1 << grid.depth) - 1));
}
`;

interface Targets {
  planes: Readonly<Textures>;
  ctuSize: number;
  output: Textures;
  grid: GPUBuffer;
  views: GPUTextureView[];
  inputs: GPUBindGroup[];
}

function release(targets?: Targets): void {
  targets?.grid.destroy();
  targets?.output.forEach((texture) => texture.destroy());
}

export async function createSAOFilter(device: GPUDevice): Promise<SAOFilter> {
  const module = device.createShaderModule({ code: SHADER });
  const compile = (format: GPUTextureFormat) =>
    device.createRenderPipelineAsync({
      layout: "auto",
      vertex: { module, entryPoint: "vertexMain" },
      fragment: { module, entryPoint: "fragmentMain", targets: [{ format }] },
    });
  const [main, main10] = await Promise.all([compile("r8uint"), compile("r16uint")]);
  let targets: Targets | undefined;

  return {
    encode(encoder, planes, { ctuSize, params }, bitDepth) {
      const { width, height } = planes[0];
      const columns = Math.ceil(width / ctuSize);
      const format = bitDepth === 8 ? "r8uint" : "r16uint";
      if (
        (bitDepth !== 8 && bitDepth !== 10) ||
        ![16, 32, 64].includes(ctuSize) ||
        params.length !== columns * Math.ceil(height / ctuSize) * 6 ||
        planes.some(
          (p, i) =>
            p.format !== format ||
            (i !== 0 && (p.width !== Math.ceil(width / 2) || p.height !== Math.ceil(height / 2))),
        )
      )
        throw new Error("Invalid HEVC sample offset parameters.");

      const pipeline = bitDepth === 8 ? main : main10;
      if (
        !targets ||
        ctuSize !== targets.ctuSize ||
        planes.some((p, i) => p !== targets!.planes[i])
      ) {
        release(targets);
        const grid = device.createBuffer({
          size: 16 + params.byteLength,
          usage: GPUBufferUsage.STORAGE | GPUBufferUsage.COPY_DST,
        });
        device.queue.writeBuffer(
          grid,
          0,
          new Uint32Array([columns, Math.log2(ctuSize), bitDepth, 0]),
        );
        const output = planes.map((texture) =>
          device.createTexture({
            size: [texture.width, texture.height],
            format,
            usage:
              GPUTextureUsage.RENDER_ATTACHMENT |
              GPUTextureUsage.TEXTURE_BINDING |
              GPUTextureUsage.COPY_SRC,
          }),
        ) as Textures;
        targets = {
          planes: [...planes],
          ctuSize,
          grid,
          output,
          views: output.map((t) => t.createView()),
          inputs: planes.map((t) =>
            device.createBindGroup({
              layout: pipeline.getBindGroupLayout(0),
              entries: [
                { binding: 0, resource: t.createView() },
                { binding: 1, resource: { buffer: grid } },
              ],
            }),
          ),
        };
      }
      device.queue.writeBuffer(targets.grid, 16, params);
      for (let i = 0; i < 3; i++) {
        const pass = encoder.beginRenderPass({
          colorAttachments: [
            {
              view: targets.views[i]!,
              loadOp: "clear",
              storeOp: "store",
            },
          ],
        });
        pass.setPipeline(pipeline);
        pass.setBindGroup(0, targets.inputs[i]!);
        pass.draw(3, 1, 0, i);
        pass.end();
      }
      return targets.output;
    },
    destroy() {
      release(targets);
      targets = undefined;
    },
  };
}
