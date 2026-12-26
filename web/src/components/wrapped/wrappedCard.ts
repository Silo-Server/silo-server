import { monthName } from "./wrappedFormat";

// Only formatted labels and aggregate numbers reach the canvas. No catalog
// artwork, individual dates, URLs, profile fields or page screenshots.
interface Stat {
  value: string;
  label: string;
}
export interface CardStats {
  movies: Stat;
  episodes: Stat;
  activity: Stat;
  record?: Stat;
}
export interface CardTotals {
  year: number;
  heading: string;
  runtime: string;
  months: number[];
  stats: CardStats;
  estimate?: string;
}
export interface CardText extends CardTotals {
  brand: string;
  yearLabel: string;
  peak: string;
}

function reel(ctx: CanvasRenderingContext2D, cx: number, cy: number, radius: number) {
  ctx.save();
  ctx.translate(cx, cy);
  ctx.scale(radius, radius);
  const shape = new Path2D();
  function hole(x: number, y: number, r: number) {
    shape.moveTo(x + r, y);
    shape.arc(x, y, r, 0, Math.PI * 2);
  }
  hole(0, 0, 1);
  hole(0, 0, 0.15);
  for (let i = 0; i < 6; i++) {
    const angle = (i / 3) * Math.PI;
    hole(0.64 * Math.cos(angle), 0.64 * Math.sin(angle), 0.25);
  }
  ctx.fill(shape, "evenodd");
  ctx.restore();
}

export async function renderCard(card: CardText, portrait: boolean) {
  const canvas = document.createElement("canvas");
  const width = (canvas.width = portrait ? 1080 : 2000);
  const height = (canvas.height = portrait ? 1350 : 1125);
  const ctx = canvas.getContext("2d");
  if (!ctx) throw new Error("Canvas unavailable");
  const rtl = document.documentElement.dir === "rtl";
  ctx.direction = rtl ? "rtl" : "ltr";
  ctx.textBaseline = "middle";
  const paper = "#fff3d6";
  const ink = "#211950";
  const backing = "#3733af";
  const coral = "#ff8969";
  const stock = "#b2b5ff";

  // The detachable stub runs down the outside edge on desktop, across
  // the bottom on a phone. Mirror positions, but never flip the type.
  const edge = portrait ? 30 : 48;
  const body = portrait ? width - 2 * edge : 1440;
  const seam = portrait ? 1040 : edge + body;
  const center = edge + body / 2;
  const start = (x: number) => (rtl ? width - x : x);
  const block = (x: number, y: number, w: number, h: number, color: string) => {
    ctx.fillStyle = color;
    ctx.fillRect(start(x), y, rtl ? -w : w, h);
  };
  const dot = (x: number, y: number, radius: number, color: string) => {
    ctx.beginPath();
    ctx.arc(start(x), y, radius, 0, 2 * Math.PI);
    ctx.fillStyle = color;
    ctx.fill();
  };
  ctx.textAlign = "center";
  const font = (px: number) => `800 ${px}px "Plus Jakarta Sans", sans-serif`;
  const write = (text: string, x: number, y: number, w: number, size: number, color = ink) => {
    ctx.font = font(size);
    const measured = ctx.measureText(text).width;
    if (measured > w) ctx.font = font((size * w) / measured);
    ctx.fillStyle = color;
    ctx.fillText(text, start(x), y, w);
  };

  block(0, 0, width, height, backing);
  ctx.beginPath();
  ctx.roundRect(edge, edge, width - 2 * edge, height - 2 * edge, 38);
  ctx.clip();
  block(edge, edge, body, height - 2 * edge, paper);

  const mast = portrait ? 100 : 138;
  for (const direction of [-1, 1]) {
    const mark = center + direction * body * 0.319;
    dot(mark, mast, 14, coral);
    block(mark + direction * 34, mast - 4, direction * (body * 0.18 - 88), 8, ink);
  }
  write(card.brand, center, mast, body * 0.58, portrait ? 74 : 82);
  write(card.heading, center, portrait ? 175 : 224, body - 110, 46);
  write(
    card.runtime,
    center,
    (portrait ? 286 : 359) + (card.estimate ? 0 : 18),
    body - 100,
    (portrait ? 132 : 184) * (card.estimate ? 0.87 : 1),
    backing,
  );
  if (card.estimate) write(card.estimate, center, portrait ? 383 : 483, body - 132, 32);

  const { movies, episodes, activity, record } = card.stats;
  const stats = record ? [movies, episodes, activity, record] : [movies, episodes, activity];
  const columns = portrait ? 2 : stats.length;
  const col = (body - 64) / columns;
  stats.forEach(({ value, label }, i) => {
    const row = portrait ? (i < 2 ? 450 : 580) : 559;
    const x = portrait && i === 2 && !record ? center : edge + 32 + col * ((i % columns) + 0.5);
    if (i % columns) block(x - col / 2, row - 32, 3, portrait ? 96 : 130, "#d4c7ae");
    const size = portrait ? 34 : 38;
    const y = row + (portrait ? 62 : 86);
    ctx.font = font(size);
    // Balance longer labels across two lines before reducing the type.
    let lines = [label];
    let widest = ctx.measureText(label).width;
    if (widest > col * 1.15) {
      for (const { index } of label.matchAll(/ /g)) {
        const pair = [label.slice(0, index), label.slice(index + 1)];
        const longest = Math.max(...pair.map((s) => ctx.measureText(s).width));
        if (longest < widest) {
          widest = longest;
          lines = pair;
        }
      }
    }
    const stacked = lines.length > 1;
    const valueSize = portrait ? 62 : 84;
    write(value, x, row - (stacked ? 5 : 0), col - 30, stacked ? valueSize - 12 : valueSize);
    const fitted = Math.min(stacked ? size - 6 : size, (size * (col - 24)) / widest);
    lines.forEach((line, n) =>
      write(line, x, y + (n - (lines.length - 1) / 2) * (fitted + 3), col - 24, fitted),
    );
  });

  // Perforated film strip. Each frame shows one month's actual watch time.
  const top = portrait ? 681 : 705;
  const bottom = portrait ? seam : height - edge;
  block(edge, top, body, bottom - top, ink);
  const step = body / (portrait ? 24 : 34);
  for (let i = 0; i < Math.round(body / step); i++) {
    const x = edge + step * (i + 0.5) - 10;
    block(x, top + 14, 20, 13, paper);
    block(x, bottom - 27, 20, 13, paper);
  }
  if (card.peak) write(card.peak, center, top + 78, body - 110, 42, paper);
  const max = Math.max(...card.months);
  const baseline = bottom - 94;
  const chartHeight = portrait ? 152 : 162;
  const slot = (body - 104) / 12;
  card.months.forEach((seconds, i) => {
    const x = edge + 52 + (i + 0.5) * slot;
    const h = max ? Math.max(6, (seconds / max) * chartHeight) : 6;
    ctx.beginPath();
    ctx.roundRect(start(x) - slot * 0.36, baseline - h, slot * 0.72, h, 7);
    ctx.fillStyle = seconds === 0 ? "#675f88" : seconds === max ? coral : stock;
    ctx.fill();
    write(monthName(i, "short"), x, baseline + 35, slot - 5, 32, paper);
  });

  const stub = portrait ? height - edge - seam : width - edge - seam;
  const length = portrait ? body : height - edge * 2;
  if (portrait) block(edge, seam, body, stub, coral);
  else block(seam, edge, stub, length, coral);
  const mid = seam + stub / 2;
  ctx.fillStyle = ink;
  if (portrait) {
    reel(ctx, start(edge + 161), mid, 106);
    write(card.yearLabel, center, mid, 421, 156);
  } else {
    reel(ctx, start(mid), 305, 168);
    write(card.yearLabel, mid, 615, stub - 65, 155);
  }
  // Decorative ticket stripes are identical for every profile and server.
  for (let x = 0; x < 320; x += 16) {
    const w = x % 48 === 0 ? 12 : 6;
    if (portrait) block(width - edge - 123 - x / 2, mid - 76, w / 2, 152, ink);
    else block(mid - 160 + x, 803, w, 156, ink);
  }
  const punch = (offset: number, radius: number) => {
    if (portrait) dot(edge + offset, seam, radius, backing);
    else dot(seam, edge + offset, radius, backing);
  };
  punch(0, 38);
  punch(length, 38);
  for (let i = 2; i < 30; i++) punch((length * i) / 31, 7);

  return new Promise<File>((resolve, reject) =>
    canvas.toBlob((blob) => {
      if (!blob) return reject(new Error("PNG unavailable"));
      resolve(new File([blob], `silo-wrapped-${card.year}.png`, { type: "image/png" }));
    }, "image/png"),
  );
}
