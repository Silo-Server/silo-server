const UNSPACED_SCRIPT = /[\p{Script=Han}\p{Script=Hiragana}\p{Script=Katakana}\p{Script=Thai}]/u;
let segmenter: Intl.Segmenter | undefined;

/** Puts spaces between the words of a language that writes none. */
function spaceWords(text: string): string {
  if (!UNSPACED_SCRIPT.test(text) || typeof Intl.Segmenter !== "function") return text;
  segmenter ??= new Intl.Segmenter(undefined, { granularity: "word" });
  return Array.from(segmenter.segment(text), ({ segment }) => segment).join(" ");
}

/**
 * The words of a text for matching: lower case, without accents or
 * punctuation. Letters and digits of any script count, since labels are
 * matched in the interface language.
 */
export function searchWords(text: string): string[] {
  const normalized = spaceWords(text)
    .toLowerCase()
    .normalize("NFKD")
    .replace(/[\u0300-\u036f'’]/g, "")
    .replace(/[^\p{L}\p{N}\p{M}]+/gu, " ")
    .trim();
  return normalized ? normalized.split(" ") : [];
}

const ENDINGS = ["ings", "ing", "ies", "ied", "ers", "er", "ed", "es", "s", "ly"];

/** A rough English stem, so "downloading" and "downloads" match "download". */
export function stem(word: string): string {
  if (!/^[a-z]+$/.test(word)) return word;
  let result = word;
  const ending = ENDINGS.find((end) => word.endsWith(end) && word.length - end.length >= 3);
  if (ending) {
    result = word.slice(0, -ending.length) + (ending === "ies" || ending === "ied" ? "y" : "");
  }
  if (result.length > 3 && result.at(-1) === result.at(-2)) result = result.slice(0, -1);
  return result.length > 4 ? result.replace(/e+$/, "") : result;
}

/** Whether two words differ by one letter added, dropped, changed or swapped with its neighbor. */
export function isOneTypoApart(a: string, b: string): boolean {
  if (Math.abs(a.length - b.length) > 1) return false;
  let i = 0;
  while (i < a.length && a[i] === b[i]) i += 1;
  return (
    a.slice(i + 1) === b.slice(i + 1) ||
    a.slice(i) === b.slice(i + 1) ||
    a.slice(i + 1) === b.slice(i) ||
    (a[i] === b[i + 1] && a[i + 1] === b[i] && a.slice(i + 2) === b.slice(i + 2))
  );
}
