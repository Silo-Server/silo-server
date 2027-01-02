/** Prefer the cut name as supplied, keeping its punctuation and capitalization. */
export function editionName(raw?: string, key?: string): string {
  return raw?.trim() || humanizeEditionKey(key?.trim() ?? "");
}

function humanizeEditionKey(value: string): string {
  return value
    .split(/[_-]+/)
    .filter(Boolean)
    .map((part) => {
      if (part.toLowerCase() === "imax") {
        return "IMAX";
      }
      return `${part.charAt(0).toUpperCase()}${part.slice(1)}`;
    })
    .join(" ");
}
