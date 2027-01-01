import { pathInText } from "@/lib/pathInText";

import type { AnySource } from "./sourceHealth";

/** Stands for everything after the stored address's host. */
const HIDDEN_PATH = "/•••";

/**
 * Where a source's stored web address is, with dots for the rest of it, which
 * can hold account details. A tuner's address is its host: nothing is left out.
 */
export function StoredOrigin({ origin, tuner }: { origin: string; tuner: boolean }) {
  return (
    <bdi dir="ltr" className="[overflow-wrap:anywhere]">
      {origin}
      {tuner ? null : <span className="text-muted-foreground">{HIDDEN_PATH}</span>}
    </bdi>
  );
}

/** Where a source or guide source is read from: its file, or its address as far as it is shown. */
export function SourceAddress({ source }: { source: AnySource }) {
  if (source.address_file)
    return (
      <bdi dir="ltr" className="[overflow-wrap:anywhere]">
        {pathInText(source.address_file)}
      </bdi>
    );
  if (!source.address_origin) return null;
  return (
    <StoredOrigin
      origin={source.address_origin}
      tuner={"kind" in source && source.kind === "tuner"}
    />
  );
}
