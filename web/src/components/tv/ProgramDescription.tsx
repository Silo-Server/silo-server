import { useId, useRef, useState } from "react";

import { useClampOverflow } from "@/hooks/useClampOverflow";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";

/**
 * What a programme is about, to read: four lines, and the rest behind
 * "More" when there is more. Whether there is more is read from the text as
 * it is laid out: its width, its script and its line breaks decide, not its
 * length. A text that fits is shown whole, with nothing to press.
 */
export function ProgramDescription({ text }: { text: string }) {
  const t = useT();
  const id = useId();
  const shown = useRef<HTMLParagraphElement>(null);
  const [open, setOpen] = useState(false);
  // Only a closed text can be cut: open, it shows all it has.
  const cut = useClampOverflow(shown, !open, text);
  return (
    <div className="min-w-0">
      <p
        ref={shown}
        id={id}
        dir="auto"
        data-clamp-cut={(cut && !open) || undefined}
        className={cn(
          // A guide's text may hold a long address or a word with no break in it.
          "bidi-text text-secondary-foreground text-sm leading-relaxed [overflow-wrap:anywhere]",
          !open && "line-clamp-4",
        )}
      >
        {text}
      </p>
      {cut || open ? (
        <button
          type="button"
          aria-expanded={open}
          aria-controls={id}
          onClick={() => setOpen(!open)}
          className="text-muted-foreground hover:text-foreground focus-visible:ring-ring mt-1 rounded-md py-0.5 text-xs font-semibold outline-none focus-visible:ring-2"
        >
          {open ? t("web.tv.detail.less") : t("web.tv.detail.more")}
        </button>
      ) : null}
    </div>
  );
}
