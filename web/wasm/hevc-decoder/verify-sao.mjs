// Run "node web/wasm/hevc-decoder/verify-sao.mjs" and open the printed
// loopback URL in a WebGPU browser. Requires web dependencies and FFmpeg
// with libx265. All fixtures are generated locally. Exit after one result.
import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { build } from "vite";

const files = new Map();
const result = await build({
  root: import.meta.dirname,
  configFile: false,
  publicDir: false,
  logLevel: "error",
  worker: { format: "es" },
  build: {
    target: "es2022",
    write: false,
    rollupOptions: {
      input: join(import.meta.dirname, "verify-sao-worker.mjs"),
      output: { entryFileNames: "worker.js" },
    },
  },
});
for (const part of result.output)
  files.set("/" + part.fileName, part.type === "chunk" ? part.code : part.source);

const dir = mkdtempSync(join(tmpdir(), "sao-"));
const ffmpeg = (...args) => execFileSync("ffmpeg", ["-v", "error", "-nostdin", ...args]);
try {
  for (const [name, format] of [
    ["main", "yuv420p"],
    ["main10", "yuv420p10le"],
  ]) {
    const path = join(dir, name + ".mp4");
    ffmpeg(
      "-f",
      "lavfi",
      "-i",
      "testsrc2=s=3840x2160:r=30,noise=alls=8:allf=t+u:all_seed=812,format=" + format,
      "-frames:v",
      "24",
      "-c:v",
      "libx265",
      "-preset",
      "veryfast",
      "-crf",
      "21",
      "-x265-params",
      "log-level=error:pools=4:frame-threads=2:bframes=4:sao=1",
      "-tag:v",
      "hvc1",
      path,
    );
    const ref = ffmpeg("-i", path, "-f", "framehash", "-hash", "sha256", "-")
      .toString()
      .match(/[a-f\d]{64}/g);
    if (ref?.length !== 24) throw new Error("Unexpected reference length");
    files.set("/" + name + ".sha", JSON.stringify(ref));
    files.set("/" + name + ".mp4", readFileSync(path));
  }
} finally {
  rmSync(dir, { recursive: true, force: true });
}

files.set(
  "/",
  `<!doctype html><link rel="icon" href="data:,"><title>HEVC sample adaptive offset</title>
<pre>Checking WebGPU output against FFmpeg…</pre><script>
const worker = new Worker("/worker.js", {type: "module"});
function finish(text) {
  document.querySelector("pre").textContent = text;
  worker.terminate();
  fetch("/result", {method:"POST",body:text});
}
worker.onmessage = e => finish(e.data);
worker.onerror = e => finish(e.message);
</script>`,
);

const server = createServer(async (req, res) => {
  if (
    req.url === "/result" &&
    req.method === "POST" &&
    req.headers["sec-fetch-site"] === "same-origin"
  ) {
    let text = "";
    for await (const chunk of req) {
      text += chunk;
      if (text.length > 2048) {
        res.writeHead(413).end();
        return;
      }
    }
    if (!text.startsWith("PASS ")) process.exitCode = 1;
    console.log(text.replace(/[^ -~]/g, ""));
    res.end();
    server.close();
    return;
  }
  const file = files.get(req.url);
  if (!file) {
    res.writeHead(404).end();
    return;
  }
  res.setHeader("Document-Isolation-Policy", "isolate-and-credentialless");
  res.setHeader(
    "Content-Type",
    req.url === "/"
      ? "text/html; charset=utf-8"
      : req.url.endsWith(".js")
        ? "text/javascript"
        : req.url.endsWith(".wasm")
          ? "application/wasm"
          : "application/octet-stream",
  );
  res.end(file);
});
server.listen(0, "127.0.0.1", () =>
  console.log("Open http://127.0.0.1:" + server.address().port + "/"),
);
