import { useId, useState, type KeyboardEvent } from "react";

import { cn } from "@/lib/utils";
import { formatTime } from "@/player/utils/formatTime";

// Between two sentences of one paragraph.
const SPACE = " ";

/** One sentence of a recap and the subtitle line it rests on, when it rests on one. */
export interface RecapSentence {
  text: string;
  line?: { text: string; start_seconds: number };
}

/**
 * A recap as a short read. Choosing a sentence shows, under the text, the subtitle line it rests
 * on, so the viewer can check it. The sentences are inline text that acts as buttons: a real
 * button is a box and would break the paragraph. Every text here comes from the AI provider or
 * the subtitles, and renders as text, never as markup.
 */
export function RecapRead({ sentences }: { sentences: readonly RecapSentence[] }) {
  const sourceId = useId();
  const [chosen, setChosen] = useState<number | null>(null);
  const line = chosen === null ? undefined : sentences[chosen]?.line;
  const toggle = (index: number) => setChosen(chosen === index ? null : index);
  const onKeyDown = (event: KeyboardEvent, index: number) => {
    if (event.key !== "Enter" && event.key !== " ") return;
    event.preventDefault();
    toggle(index);
  };
  return (
    <>
      <p dir="auto" className="bidi-text text-[0.9375rem] leading-relaxed">
        {sentences.map((sentence, index) => (
          <span key={index}>
            {sentence.line ? (
              <span
                role="button"
                tabIndex={0}
                aria-expanded={chosen === index}
                aria-controls={sourceId}
                onClick={() => toggle(index)}
                onKeyDown={(event) => onKeyDown(event, index)}
                className={cn(
                  "hover:bg-accent focus-visible:ring-ring cursor-pointer rounded-sm box-decoration-clone px-0.5 transition-colors outline-none focus-visible:ring-2",
                  chosen === index && "bg-accent",
                )}
              >
                {sentence.text}
              </span>
            ) : (
              sentence.text
            )}
            {SPACE}
          </span>
        ))}
      </p>
      <div id={sourceId} hidden={!line}>
        {line ? (
          <p className="border-border mt-2 border-s-2 ps-3 text-[0.8125rem]">
            <span dir="auto" className="bidi-text block">
              {line.text}
            </span>
            <span className="text-muted-foreground tabular-nums">
              {formatTime(line.start_seconds)}
            </span>
          </p>
        ) : null}
      </div>
    </>
  );
}
