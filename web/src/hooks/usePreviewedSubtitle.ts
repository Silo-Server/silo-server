import { useState } from "react";
import { drawnSubtitleAt, type DrawnSubtitle, type SubtitlePreset } from "@/lib/subtitlePosition";

/**
 * Where a preview draws its text, for controls that step from there. What
 * measures it, the preview or a SubtitleScreenMeasure for this very screen,
 * gets `setMeasured` as its `onMeasure`.
 */
export function usePreviewedSubtitle(position: SubtitlePreset) {
  const [measured, setMeasured] = useState<DrawnSubtitle>();
  return { drawn: measured ?? drawnSubtitleAt(position), setMeasured };
}
