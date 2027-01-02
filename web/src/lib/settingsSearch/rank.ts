import { meaningOf } from "./synonyms";
import { isFiller, isOneTypoApart, searchWords, stem } from "./words";

/** One thing search can find: a settings page, or one setting on it. */
export interface SearchDocument {
  title: string;
  /** The title in English, when the interface is in another language. */
  englishTitle?: string;
  /** Several documents have this title, so it says little without its context. */
  sharedTitle?: boolean;
  /** Where it sits: its section, and for a setting its page. */
  context: string;
  description?: string;
  /** Topics it touches; a page can share these with others. */
  keywords?: readonly string[];
  /** Ways to ask for it. */
  phrases: readonly string[];
}

const TITLE_WEIGHT = 0.8;
const SHARED_TITLE_WEIGHT = 0.5;
const PHRASE_WEIGHT = 0.75;
const KEYWORD_WEIGHT = 0.5;
const DESCRIPTION_WEIGHT = 0.6;
const CONTEXT_WEIGHT = 0.7;
/** How much a long text dilutes a match on one of its words. */
const LENGTH_PENALTY = 0.03;
/** What a title or phrase adds for how much of the question it covers by itself. */
const WHOLE_TEXT_WEIGHT = 0.4;

/** What a filler word counts for: enough to tell two close phrases apart. */
const FILLER_SHARE = 0.2;

const SYNONYM_MATCH = 0.8;
const PREFIX_MATCH = 0.7;
const TYPO_MATCH = 0.75;
const INSIDE_MATCH = 0.5;

/** A text of a document. */
interface Field {
  document: number;
  /** What one matched word of it is worth. */
  wordValue: number;
  /** Its weight when compared as a whole; 0 for a description or context. */
  wholeWeight: number;
  /** The summed rarity of its telling words. */
  rarity: number;
}

interface Word {
  text: string;
  meaning: string;
  /** Rare words say more about a document than common ones. */
  rarity: number;
  /** The fields that contain it, by number. */
  fields: number[];
}

export interface SearchIndex {
  documents: number;
  fields: Field[];
  words: Word[];
}

export function buildSearchIndex(documents: readonly SearchDocument[]): SearchIndex {
  const fields: Field[] = [];
  const words = new Map<string, Word>();
  // The same few thousand words come up again and again.
  const stems = new Map<string, string>();
  const stemOnce = (word: string) => {
    let stemmed = stems.get(word);
    if (stemmed === undefined) stems.set(word, (stemmed = stem(word)));
    return stemmed;
  };

  documents.forEach((document, number) => {
    const add = (text: string | undefined, weight: number, comparedWhole: boolean) => {
      const stemmedWords = text ? searchWords(text).map(stemOnce) : [];
      if (stemmedWords.length === 0) return;
      const field = fields.length;
      fields.push({
        document: number,
        wordValue: weight / (1 + LENGTH_PENALTY * stemmedWords.length),
        wholeWeight: comparedWhole ? weight : 0,
        rarity: 0,
      });
      for (const stemmed of new Set(stemmedWords)) {
        let word = words.get(stemmed);
        if (!word) {
          word = { text: stemmed, meaning: meaningOf(stemmed), rarity: 0, fields: [] };
          words.set(stemmed, word);
        }
        word.fields.push(field);
      }
    };
    const titleWeight = document.sharedTitle ? SHARED_TITLE_WEIGHT : TITLE_WEIGHT;
    add(document.title, titleWeight, true);
    add(document.englishTitle, titleWeight, true);
    add(document.context, CONTEXT_WEIGHT, false);
    add(document.description, DESCRIPTION_WEIGHT, false);
    for (const keyword of document.keywords ?? []) add(keyword, KEYWORD_WEIGHT, true);
    for (const phrase of document.phrases) add(phrase, PHRASE_WEIGHT, true);
  });

  for (const word of words.values()) {
    const uses = new Set(word.fields.map((field) => fields[field]!.document)).size;
    word.rarity = Math.log(1 + documents.length / (uses + 0.5));
    if (isFiller(word.text)) continue;
    for (const field of word.fields) fields[field]!.rarity += word.rarity;
  }
  return { documents: documents.length, fields, words: [...words.values()] };
}

/** How well each document answers `query`, in index order. 0 means not at all. */
export function scoreDocuments(index: SearchIndex, query: string): Float64Array {
  const scores = new Float64Array(index.documents);
  const all = [...new Set(searchWords(query).map(stem))];
  const onlyFiller = all.every(isFiller);
  // The last word may still be being typed, so any start of it counts.
  const last = all.at(-1);
  const asked = all.map((text) => {
    const matches = matchingWords(index.words, text, text === last ? 1 : 3);
    // A word nothing here mentions still counts as unanswered, as a rare one would.
    const rarity =
      matches.length > 0
        ? Math.max(...matches.map(({ word }) => word.rarity))
        : Math.log(1 + index.documents);
    return { matches, rarity: onlyFiller || !isFiller(text) ? rarity : rarity * FILLER_SHARE };
  });
  const total = asked.reduce((sum, { rarity }) => sum + rarity, 0);
  if (total === 0) return scores;

  // For each field: how much of the question it covers, and with how much of itself.
  const covered = new Map<number, { asked: number; own: number }>();
  for (const { matches, rarity } of asked) {
    const bestInField = new Map<number, { certainty: number; word: Word }>();
    for (const { word, certainty } of matches) {
      for (const field of word.fields) {
        if (certainty > (bestInField.get(field)?.certainty ?? 0)) {
          bestInField.set(field, { certainty, word });
        }
      }
    }
    const bestInDocument = new Map<number, number>();
    for (const [number, { certainty, word }] of bestInField) {
      const field = index.fields[number]!;
      const value = field.wordValue * certainty;
      if (value > (bestInDocument.get(field.document) ?? 0)) {
        bestInDocument.set(field.document, value);
      }
      if (field.wholeWeight === 0) continue;
      const cover = covered.get(number) ?? { asked: 0, own: 0 };
      cover.asked += certainty * rarity;
      if (!isFiller(word.text)) cover.own += word.rarity;
      covered.set(number, cover);
    }
    for (const [document, value] of bestInDocument) scores[document]! += (value * rarity) / total;
  }

  const bestWhole = new Map<number, number>();
  for (const [number, { asked: answered, own }] of covered) {
    const field = index.fields[number]!;
    const ownShare = field.rarity > 0 ? Math.min(1, own / field.rarity) : 1;
    const value = field.wholeWeight * (answered / total) * Math.sqrt(ownShare);
    if (value > (bestWhole.get(field.document) ?? 0)) bestWhole.set(field.document, value);
  }
  for (const [document, value] of bestWhole) scores[document]! += WHOLE_TEXT_WEIGHT * value;
  return scores;
}

/** The indexed words `text` may stand for, and how sure each match is. */
function matchingWords(words: readonly Word[], text: string, minPrefix: number) {
  const matches: { word: Word; certainty: number }[] = [];
  const meaning = meaningOf(text);
  const known = words.some((word) => word.text === text);
  for (const word of words) {
    let certainty = 0;
    if (word.text === text) certainty = 1;
    else if (word.meaning === meaning) certainty = SYNONYM_MATCH;
    else if (text.length >= minPrefix && word.text.startsWith(text)) certainty = PREFIX_MATCH;
    else if (!known && text.length >= 4 && isOneTypoApart(text, word.text)) certainty = TYPO_MATCH;
    else if (text.length >= 4 && word.text.includes(text)) certainty = INSIDE_MATCH;
    if (certainty > 0) matches.push({ word, certainty });
  }
  return matches;
}
