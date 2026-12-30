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
  const lower = text.toLowerCase();
  // Most phrases are plain English, which needs none of the slower steps.
  if (/^[\x20-\x7e]*$/.test(lower)) return lower.replaceAll("'", "").match(/[a-z0-9]+/g) ?? [];
  const normalized = spaceWords(lower)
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

/** Words of a question that say nothing about which setting it is about. */
const FILLER = new Set(
  (
    "how do does did i to the a an my is are can you it in on of for me and or what where why when not with " +
    "be from this that at so if im dont cant wont doesnt isnt want turn set make change keep stop let have has " +
    "there their they them we us our your any all some up off out by as was will would should could please help " +
    "need way one everyone everybody someone somebody something anything people see " +
    "use using used get getting got just really always still even also too very " +
    "silo setting settings option options"
  )
    .split(" ")
    .map(stem),
);

export function isFiller(stemmedWord: string): boolean {
  return FILLER.has(stemmedWord);
}
