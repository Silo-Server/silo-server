import { monthName } from "./wrappedFormat";

// The only image on the ticket is the bundled mark. Keep instance branding,
// catalog artwork, individual dates and profile fields out of the export.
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
  watchingStyle?: string;
}
export interface CardText extends CardTotals {
  brand: string;
  yearLabel: string;
  peak: string;
  styleLine?: string;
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

export async function loadCardMark() {
  const mark = new Image();
  mark.src = "/silo-mark.svg";
  // Save and Share both need the PNG, even if the logo request never finishes.
  let timer: number | undefined;
  try {
    return await Promise.race([
      mark.decode().then(() => mark),
      new Promise<null>((resolve) => {
        timer = window.setTimeout(() => {
          mark.removeAttribute("src");
          resolve(null);
        }, 1500);
      }),
    ]);
  } catch {
    return null;
  } finally {
    window.clearTimeout(timer);
  }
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
  // Use the fixed Silo website and docs palette, independent of server settings.
  const paper = "#101820";
  const ink = "#f1f4f8";
  const backing = "#05070d";
  const secondary = "#bfc8d3";
  const stock = "#7ba4ff";
  const blue = "#0034fb";
  const red = "#f50b4f";
  const orange = "#fa7604";
  const mark = await loadCardMark();

  // The detachable stub runs down the outside edge on desktop, across
  // the bottom on a phone. Mirror positions, but never flip the type.
  const edge = portrait ? 30 : 48;
  const body = portrait ? width - 2 * edge : 1440;
  const seam = portrait ? 1040 : edge + body;
  const center = edge + body / 2;
  const start = (x: number) => (rtl ? width - x : x);
  const block = (x: number, y: number, w: number, h: number, color: string | CanvasGradient) => {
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
  const markHeight = portrait ? 88 : 102;
  const markWidth = mark ? (markHeight * mark.naturalWidth) / mark.naturalHeight : 0;
  const gap = mark ? markWidth + 24 : 0;
  const titleSize = portrait ? 70 : 78;
  ctx.font = font(titleSize);
  const titleWidth = Math.min(body * 0.72, ctx.measureText(card.brand).width);
  const markX = center - (titleWidth + gap) / 2;
  if (mark) {
    // Move the logo for RTL, but keep the play triangle pointing right.
    ctx.drawImage(
      mark,
      start(markX) - (rtl ? markWidth : 0),
      mast - markHeight / 2,
      markWidth,
      markHeight,
    );
  }
  write(card.brand, center + gap / 2, mast, titleWidth, titleSize);
  const stripe = ctx.createLinearGradient(start(edge), 0, start(edge + body), 0);
  stripe.addColorStop(0, paper);
  stripe.addColorStop(0.25, blue);
  stripe.addColorStop(0.55, red);
  stripe.addColorStop(0.8, orange);
  stripe.addColorStop(1, paper);
  block(edge, portrait ? 153 : 198, body, 4, stripe);
  write(card.heading, center, portrait ? 191 : 241, body - 110, 42, secondary);
  write(
    card.runtime,
    center,
    (portrait ? 299 : 369) + (card.estimate ? 0 : 18),
    body - 100,
    (portrait ? 132 : 184) * (card.estimate ? 0.78 : 1),
    ink,
  );
  if (card.estimate) write(card.estimate, center, portrait ? 390 : 489, body - 132, 32, secondary);

  const { movies, episodes, activity, record } = card.stats;
  const stats = record ? [movies, episodes, activity, record] : [movies, episodes, activity];
  const columns = portrait ? 2 : stats.length;
  const col = (body - 64) / columns;
  stats.forEach(({ value, label }, i) => {
    const row = portrait ? (i < 2 ? 450 : 580) : 559;
    const x = portrait && i === 2 && !record ? center : edge + 32 + col * ((i % columns) + 0.5);
    if (i % columns) block(x - col / 2, row - 32, 3, portrait ? 96 : 130, "#2a3745");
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
      write(line, x, y + (n - (lines.length - 1) / 2) * (fitted + 3), col - 24, fitted, secondary),
    );
  });

  // Perforated film strip. Each frame shows one month's actual watch time.
  const top = portrait ? 681 : 705;
  const bottom = portrait ? seam : height - edge;
  block(edge, top, body, bottom - top, "#0b0e17");
  const step = body / (portrait ? 24 : 34);
  for (let i = 0; i < Math.round(body / step); i++) {
    const x = edge + step * (i + 0.5) - 10;
    block(x, top + 14, 20, 13, "#394a60");
    block(x, bottom - 27, 20, 13, "#394a60");
  }
  if (card.styleLine) write(card.styleLine, center, top + 78, body - 110, 50, stock);
  else if (card.peak) write(card.peak, center, top + 78, body - 110, 42, ink);
  const max = Math.max(...card.months);
  const baseline = bottom - 94;
  const chartHeight = portrait ? 152 : 162;
  const slot = (body - 104) / 12;
  card.months.forEach((seconds, i) => {
    const x = edge + 52 + (i + 0.5) * slot;
    const h = max ? Math.max(6, (seconds / max) * chartHeight) : 6;
    ctx.beginPath();
    ctx.roundRect(start(x) - slot * 0.36, baseline - h, slot * 0.72, h, 7);
    ctx.fillStyle = seconds === 0 ? "#394a60" : seconds === max ? orange : stock;
    ctx.fill();
    write(monthName(i, "short"), x, baseline + 35, slot - 5, 32, secondary);
  });

  const stub = portrait ? height - edge - seam : width - edge - seam;
  const length = portrait ? body : height - edge * 2;
  const field = portrait
    ? ctx.createLinearGradient(start(edge), seam, start(width - edge), height - edge)
    : ctx.createLinearGradient(start(seam), edge, start(width - edge), height - edge);
  field.addColorStop(0, blue);
  field.addColorStop(1, "#070b82");
  if (portrait) block(edge, seam, body, stub, field);
  else block(seam, edge, stub, length, field);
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
