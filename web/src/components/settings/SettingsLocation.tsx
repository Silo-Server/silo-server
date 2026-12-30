import { Fragment } from "react";
import { ChevronRight } from "lucide-react";

/** Where a search result is, outermost first: "Playback › Settings". */
export function SettingsLocation({ parts }: { parts: readonly string[] }) {
  return (
    <span className="flex flex-wrap items-center gap-x-1">
      {parts.map((part, index) => (
        <Fragment key={part + index}>
          {index > 0 ? (
            <ChevronRight
              className="text-muted-foreground size-3 shrink-0 rtl:rotate-180"
              aria-hidden="true"
            />
          ) : null}
          <span>{part}</span>
        </Fragment>
      ))}
    </span>
  );
}
