import { useState } from "react";

import { cn } from "@/lib/utils";
import { useBranding } from "@/hooks/useBranding";

/** White-text wordmark; Silo only paints dark surfaces. */
const SILO_WORDMARK_SRC = "/silo-wordmark-sidebar.png";
const SILO_MARK_SRC = "/silo-icon-128.webp";
// Servers older than the 128 px mark lack it. During a rolling upgrade a new
// bundle can request it from one of them, so fall back to the full-size icon.
const SILO_MARK_FALLBACK_SRC = "/silo-icon-1024.png";

export type SiloBrandVariant = "wordmark" | "mark";

interface SiloBrandProps {
  className?: string;
  imageClassName?: string;
  variant?: SiloBrandVariant;
  /** Silo's own wordmark in another form, for servers without one of their own. */
  silo?: string;
}

export function SiloBrand({
  className,
  imageClassName,
  variant = "wordmark",
  silo = SILO_WORDMARK_SRC,
}: SiloBrandProps) {
  const isMark = variant === "mark";
  const { serverName, wordmarkUrl, markUrl } = useBranding();
  const [markFailed, setMarkFailed] = useState(false);
  const defaultMark = markFailed ? SILO_MARK_FALLBACK_SRC : SILO_MARK_SRC;
  const src = isMark ? (markUrl ?? defaultMark) : (wordmarkUrl ?? silo);

  return (
    <span className={cn("block shrink-0", !isMark && "overflow-hidden", className)}>
      <img
        src={src}
        alt={serverName}
        onError={src === SILO_MARK_SRC ? () => setMarkFailed(true) : undefined}
        className={cn("h-full w-full object-contain", isMark && "rounded-lg", imageClassName)}
      />
    </span>
  );
}
