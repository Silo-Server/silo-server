/**
 * The kind of a program, for the guide's "color by type": what a viewer
 * scanning the grid wants to tell apart at a glance. The server works it out
 * (the `kind` of a TV program, docs/tv-api.md); what it cannot tell, and any
 * kind this build does not know, is "other", which the guide leaves untinted.
 */
export const PROGRAM_KINDS = [
  "movie",
  "series",
  "sports",
  "news",
  "kids",
  "music",
  "documentary",
  "shopping",
] as const;

export type ProgramKind = (typeof PROGRAM_KINDS)[number] | "other";

export function programKind(program: { kind?: string } | null | undefined): ProgramKind {
  return PROGRAM_KINDS.find((kind) => kind === program?.kind) ?? "other";
}
