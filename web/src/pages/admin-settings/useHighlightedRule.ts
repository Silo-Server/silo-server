import { useEffect, useState } from "react";

/** The rule to draw attention to for a moment, such as one just added. */
export function useHighlightedRule() {
  const [highlighted, setHighlighted] = useState<string | null>(null);
  useEffect(() => {
    if (!highlighted) return;
    const timer = window.setTimeout(() => setHighlighted(null), 2500);
    return () => window.clearTimeout(timer);
  }, [highlighted]);
  return [highlighted, setHighlighted] as const;
}
