import { isOneTypoApart, searchWords, stem } from "./words";
import type { WordVectors } from "./wordVectors";

/** One thing search can find: a settings page, or one setting on it. */
export interface SearchDocument {
  title: string;
  /** The title in English, when the interface is in another language. */
  englishTitle?: string;
  /** Where it sits: its section, and for a setting its page. */
  context: string;
  description?: string;
  /** Other ways to say it. */
  phrases: readonly string[];
}

interface Field {
  weight: number;
  words: readonly number[];
}

export interface SearchIndex {
  fields: readonly (readonly Field[])[];
  /** Every indexed word stem, by the number `Field.words` uses. */
  vocabulary: readonly string[];
  /** How much each word says: rare words count for more than common ones. */
  rarity: readonly number[];
  meaning?: { vectors: WordVectors; rows: Float32Array; owners: readonly number[] };
}

const TITLE_WEIGHT = 1;
const PHRASE_WEIGHT = 0.75;
const DESCRIPTION_WEIGHT = 0.4;
const CONTEXT_WEIGHT = 0.33;
/** How much a long text dilutes a match on one of its words. */
const LENGTH_PENALTY = 0.12;
const PREFIX_MATCH = 0.7;
const TYPO_MATCH = 0.6;
const INSIDE_MATCH = 0.5;
const MEANING_WEIGHT = 0.5;

/** Words of a question that say nothing about which setting it is about. */
const FILLER = new Set(
  (
    "how do does did i to the a an my is are can you it in on of for me and or what where why when not with " +
    "be from this that at so if im dont cant wont doesnt isnt want turn set make change keep stop let have has " +
    "there their they them we us our your any all some up off out by as was will would should could please help " +
    "need way one everyone everybody someone somebody something anything people see"
  )
    .split(" ")
    .map(stem),
);

export function buildSearchIndex(
  documents: readonly SearchDocument[],
  vectors?: WordVectors,
): SearchIndex {
  const numbers = new Map<string, number>();
  const wordNumbers = (text: string) =>
    searchWords(text).map((word) => {
      const key = stem(word);
      const known = numbers.get(key);
      if (known !== undefined) return known;
      numbers.set(key, numbers.size);
      return numbers.size - 1;
    });

  const fields = documents.map((document) => [
    { weight: TITLE_WEIGHT, words: wordNumbers(document.title) },
    { weight: TITLE_WEIGHT, words: wordNumbers(document.englishTitle ?? "") },
    { weight: CONTEXT_WEIGHT, words: wordNumbers(document.context) },
    { weight: DESCRIPTION_WEIGHT, words: wordNumbers(document.description ?? "") },
    ...document.phrases.map((phrase) => ({ weight: PHRASE_WEIGHT, words: wordNumbers(phrase) })),
  ]);

  const uses = new Array<number>(numbers.size).fill(0);
  for (const document of fields) {
    for (const word of new Set(document.flatMap((field) => field.words))) uses[word]! += 1;
  }

  return {
    fields,
    vocabulary: [...numbers.keys()],
    rarity: uses.map((count) => Math.log(1 + documents.length / (count + 0.5))),
    meaning: vectors && indexMeaning(documents, vectors),
  };
}

function indexMeaning(documents: readonly SearchDocument[], vectors: WordVectors) {
  const texts = documents.flatMap((document, owner) =>
    [
      `${document.title} ${document.context} ${document.description ?? ""}`,
      document.title,
      ...document.phrases,
    ].map((text) => ({ owner, text })),
  );
  const rows = new Float32Array(texts.length * vectors.dimensions);
  texts.forEach(({ text }, row) => vectors.embed(text, rows, row * vectors.dimensions));
  return { vectors, rows, owners: texts.map(({ owner }) => owner) };
}

/** How well each document answers `query`, in index order. 0 means not at all. */
export function scoreDocuments(index: SearchIndex, query: string): number[] {
  const scores = new Array<number>(index.fields.length).fill(0);
  addWordScores(index, query, scores);
  if (index.meaning) addMeaningScores(index.meaning, query, scores);
  return scores;
}

function addWordScores(index: SearchIndex, query: string, scores: number[]) {
  const all = [...new Set(searchWords(query).map(stem))];
  const telling = all.filter((word) => !FILLER.has(word));
  // The last word may still be being typed, so any start of it counts.
  const last = all.at(-1);
  const words = (telling.length > 0 ? telling : all).map((word) => {
    const matches = matchingWords(index.vocabulary, word, word === last ? 1 : 3);
    // A word nothing here mentions still counts as unanswered, as a rare one would.
    const rarity =
      matches.size > 0
        ? Math.max(...[...matches.keys()].map((match) => index.rarity[match]!))
        : Math.log(1 + index.fields.length);
    return { matches, rarity };
  });
  const total = words.reduce((sum, { rarity }) => sum + rarity, 0);
  if (total === 0) return;

  index.fields.forEach((fields, document) => {
    for (const { matches, rarity } of words) {
      if (matches.size === 0) continue;
      let best = 0;
      for (const field of fields) {
        let match = 0;
        for (const word of field.words) match = Math.max(match, matches.get(word) ?? 0);
        if (match > 0) {
          best = Math.max(best, (field.weight * match) / (1 + LENGTH_PENALTY * field.words.length));
        }
      }
      scores[document]! += (best * rarity) / total;
    }
  });
}

/** The indexed words `word` may stand for, and how sure each match is. */
function matchingWords(
  vocabulary: readonly string[],
  word: string,
  minPrefix: number,
): Map<number, number> {
  const matches = new Map<number, number>();
  const exact = vocabulary.indexOf(word);
  if (exact >= 0) matches.set(exact, 1);
  vocabulary.forEach((candidate, number) => {
    if (number === exact) return;
    if (word.length >= minPrefix && candidate.startsWith(word)) matches.set(number, PREFIX_MATCH);
    else if (word.length >= 4 && candidate.includes(word)) matches.set(number, INSIDE_MATCH);
    else if (exact < 0 && word.length >= 4 && isOneTypoApart(word, candidate)) {
      matches.set(number, TYPO_MATCH);
    }
  });
  return matches;
}

function addMeaningScores(
  { vectors, rows, owners }: NonNullable<SearchIndex["meaning"]>,
  query: string,
  scores: number[],
) {
  const { dimensions } = vectors;
  const wanted = new Float32Array(dimensions);
  if (!vectors.embed(query, wanted, 0)) return;
  const best = new Array<number>(scores.length).fill(0);
  owners.forEach((owner, row) => {
    let similarity = 0;
    const start = row * dimensions;
    for (let i = 0; i < dimensions; i += 1) similarity += rows[start + i]! * wanted[i]!;
    if (similarity > best[owner]!) best[owner] = similarity;
  });
  best.forEach((similarity, document) => {
    scores[document]! += MEANING_WEIGHT * similarity;
  });
}
