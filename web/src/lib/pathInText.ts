const LRI = "\u2066";
const FSI = "\u2068";
const PDI = "\u2069";

/**
 * A file path for a sentence built as plain text, where `PathText` can't go:
 * it reads left to right, folder by folder, whatever language its folders and
 * the sentence are in. A message isolates its values by their first letter
 * only, so a path that begins with an Arabic folder would read backwards.
 * A path in ASCII comes back as it is.
 */
export function pathInText(path: string): string {
  if (!/\P{ASCII}/u.test(path)) return path;
  const names = path.split("/").map((name) => name && FSI + name + PDI);
  return LRI + names.join("/") + PDI;
}
