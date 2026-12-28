/**
 * The room for words in a bar's slot, in the mark's own units: the upright box
 * that stays clear of the slot's slanted, rounded ends.
 */
const MAX_WIDTH = 74;
const MAX_HEIGHT = 30;
const LARGEST = 13;
const SMALLEST = 5.8;
/** More than fits at any size, so a pasted page of text isn't measured. */
const MOST_LETTERS = 120;
export const SLOT_LINE_HEIGHT = 1.22;

export interface SlotText {
  size: number;
  lines: string[];
}

/** Breaks text between words. A single word can still be too wide. */
function wrap(text: string, fits: (line: string) => boolean): string[] {
  const lines: string[] = [];
  for (const word of text.trim().split(/\s+/)) {
    const last = lines.at(-1);
    if (last !== undefined && fits(`${last} ${word}`)) lines[lines.length - 1] = `${last} ${word}`;
    else lines.push(word);
  }
  return lines;
}

/**
 * The largest type that holds every item, each on lines of its own. `measure`
 * gives a text's width at size 1. Null when there is nothing to show.
 */
export function fitSlotText(items: string[], measure: (text: string) => number): SlotText | null {
  const texts = items.map((item) => item.trim().slice(0, MOST_LETTERS)).filter(Boolean);
  if (texts.length === 0) return null;

  for (let size = LARGEST; size >= SMALLEST; size -= 0.4) {
    const fits = (line: string) => measure(line) * size <= MAX_WIDTH;
    const lines = texts.flatMap((text) => wrap(text, fits));
    if (lines.length * size * SLOT_LINE_HEIGHT <= MAX_HEIGHT && lines.every(fits)) {
      return { size, lines };
    }
  }

  // Too long at any size: the start of each, one line apiece.
  const shown = texts.slice(0, Math.floor(MAX_HEIGHT / (SMALLEST * SLOT_LINE_HEIGHT)));
  return {
    size: SMALLEST,
    lines: shown.map((text) => {
      const letters = [...text];
      if (measure(text) * SMALLEST <= MAX_WIDTH) return text;
      while (letters.length > 1 && measure(`${letters.join("")}…`) * SMALLEST > MAX_WIDTH) {
        letters.pop();
      }
      return `${letters.join("").trimEnd()}…`;
    }),
  };
}
