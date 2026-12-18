// @vitest-environment node

import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";

/**
 * Computed WCAG contrast for the tokens high contrast mode rewrites on the
 * base theme.
 *
 * Asserting that the declarations merely exist is not enough: the block once
 * pushed every token toward white, which destroyed contrast on a light theme
 * and nothing in the suite noticed. These tests do the colour maths so a
 * changed mix percentage or base colour cannot make high contrast worse
 * silently.
 */
const css = readFileSync(fileURLToPath(new URL("./app.css", import.meta.url)), "utf8");

const THEMES = ["midnight-cinema"] as const;

/** WCAG 2.1 AA for normal-size body text. */
const AA_TEXT = 4.5;
/** WCAG 2.1 AA for user-interface component boundaries (1.4.11). */
const AA_NON_TEXT = 3;

function themeBlock(theme: string): string {
  const match = new RegExp(String.raw`\[data-theme="${theme}"\] \{([\s\S]*?)\n {2}\}`).exec(css);
  const body = match?.[1];
  if (body === undefined) throw new Error(`no block for theme ${theme}`);
  return body;
}

function rootBlocks(): string {
  return [...css.matchAll(/:root \{([\s\S]*?)\n {2}\}/g)].map((m) => m[1] ?? "").join("\n");
}

function token(body: string, name: string): string {
  const pattern = new RegExp(String.raw`^\s*--${name}:\s*([^;]+);`, "m");
  const value = pattern.exec(body)?.[1] ?? pattern.exec(rootBlocks())?.[1];
  if (value === undefined) throw new Error(`no --${name}`);
  return value.trim();
}

function oklchToRgb(expr: string): [number, number, number] {
  const match = /^oklch\(\s*([\d.]+)\s+([\d.]+)\s+([\d.]+)\s*\)$/.exec(expr);
  if (!match?.[1] || !match[2] || !match[3]) {
    throw new Error(`unsupported color literal: ${expr}`);
  }
  const L = Number(match[1]);
  const C = Number(match[2]);
  const h = (Number(match[3]) * Math.PI) / 180;
  const a = C * Math.cos(h);
  const b = C * Math.sin(h);
  const l_ = L + 0.3963377774 * a + 0.2158037573 * b;
  const m_ = L - 0.1055613458 * a - 0.0638541728 * b;
  const s_ = L - 0.0894841775 * a - 1.291485548 * b;
  const l = l_ ** 3;
  const m = m_ ** 3;
  const s = s_ ** 3;
  const r = 4.0767416621 * l - 3.3077115913 * m + 0.2309699292 * s;
  const g = -1.2684380046 * l + 2.6097574011 * m - 0.3413193965 * s;
  const bl = -0.0041960863 * l - 0.7034186147 * m + 1.707614701 * s;
  const comp = (x: number) => {
    const c = Math.max(0, Math.min(1, x));
    return c <= 0.0031308 ? 12.92 * c : 1.055 * c ** (1 / 2.4) - 0.055;
  };
  return [Math.round(comp(r) * 255), Math.round(comp(g) * 255), Math.round(comp(bl) * 255)];
}

function rgb(color: string): [number, number, number] {
  if (color.startsWith("oklch(")) return oklchToRgb(color);
  const h = color.replace("#", "");
  return [parseInt(h.slice(0, 2), 16), parseInt(h.slice(2, 4), 16), parseInt(h.slice(4, 6), 16)];
}

function luminance(hex: string): number {
  const channel = (c: number) => {
    const v = c / 255;
    return v <= 0.04045 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4;
  };
  const [r, g, b] = rgb(hex);
  return 0.2126 * channel(r) + 0.7152 * channel(g) + 0.0722 * channel(b);
}

function contrast(a: string, b: string): number {
  const la = luminance(a);
  const lb = luminance(b);
  return (Math.max(la, lb) + 0.05) / (Math.min(la, lb) + 0.05);
}

/** srgb color-mix of `pct`% `toward` into `base`, matching the CSS. */
function mix(pct: number, base: string, toward: string): string {
  const [br, bg, bb] = rgb(base);
  const [tr, tg, tb] = rgb(toward);
  const p = pct / 100;
  const channel = (t: number, b: number) =>
    Math.round(t * p + b * (1 - p))
      .toString(16)
      .padStart(2, "0");
  return `#${channel(tr, br)}${channel(tg, bg)}${channel(tb, bb)}`;
}

function highContrastColor(theme: string, name: string): string {
  const block = /html\[data-high-contrast="true"\] \{([^}]+)\}/.exec(css)?.[1];
  if (block === undefined) throw new Error("no high contrast token block");
  const value = token(block, name);
  const reference = /^var\(--([a-z-]+)\)$/.exec(value);
  if (reference?.[1]) return token(theme, reference[1]);
  const mixed = /^color-mix\(in srgb, var\(--([a-z-]+)\) ([\d.]+)%, var\(--([a-z-]+)\)\)$/.exec(
    value,
  );
  if (!mixed?.[1] || !mixed[2] || !mixed[3]) {
    throw new Error(`unsupported color expression for --${name}: ${value}`);
  }
  return mix(Number(mixed[2]), token(theme, mixed[3]), token(theme, mixed[1]));
}

describe.each(THEMES)("high contrast on %s", (theme) => {
  const body = themeBlock(theme);
  const background = token(body, "background");

  it("keeps body text readable", () => {
    expect(contrast(highContrastColor(body, "foreground"), background)).toBeGreaterThanOrEqual(
      AA_TEXT,
    );
  });

  it("does not make muted text worse than it already was", () => {
    const base = token(body, "muted-foreground-base");
    const normal = contrast(base, background);
    const boosted = contrast(highContrastColor(body, "muted-foreground"), background);
    expect(boosted).toBeGreaterThanOrEqual(normal);
    expect(boosted).toBeGreaterThanOrEqual(AA_TEXT);
  });

  // --input is the only edge a text field, select, or unchecked switch has.
  it.each(["background", "popover", "card"])(
    "keeps form-control boundaries at 3:1 on --%s, with and without high contrast",
    (surface) => {
      const behind = token(body, surface);
      expect(contrast(token(body, "input-base"), behind)).toBeGreaterThanOrEqual(AA_NON_TEXT);
      expect(contrast(highContrastColor(body, "input"), behind)).toBeGreaterThanOrEqual(
        AA_NON_TEXT,
      );
    },
  );

  // Status text sits on panels high contrast lightens; --surface-raised is the lightest.
  // Status labels also sit on 10% and 15% self-tints over --surface-hover and --surface-raised.
  it.each(["destructive", "success", "warning", "info"] as const)(
    "keeps %s text readable on raised/hovered surfaces and %s-label readable on 10%/15% tints",
    (status) => {
      const color = highContrastColor(body, status);
      const label = highContrastColor(body, `${status}-label`);
      const surfaceRaised = highContrastColor(body, "surface-raised");
      const surfaceHover = highContrastColor(body, "surface-hover");
      expect(contrast(color, surfaceRaised)).toBeGreaterThanOrEqual(AA_TEXT);
      expect(contrast(color, surfaceHover)).toBeGreaterThanOrEqual(AA_TEXT);
      expect(contrast(label, mix(10, surfaceHover, color))).toBeGreaterThanOrEqual(AA_TEXT);
      expect(contrast(label, mix(15, surfaceHover, color))).toBeGreaterThanOrEqual(AA_TEXT);
      expect(contrast(label, mix(10, surfaceRaised, color))).toBeGreaterThanOrEqual(AA_TEXT);
      expect(contrast(label, mix(15, surfaceRaised, color))).toBeGreaterThanOrEqual(AA_TEXT);
    },
  );

  it("does not make borders less visible than they already were", () => {
    const base = token(body, "border-base");
    expect(contrast(highContrastColor(body, "border"), background)).toBeGreaterThanOrEqual(
      contrast(base, background),
    );
  });
});
