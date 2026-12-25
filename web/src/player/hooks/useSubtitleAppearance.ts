import { useMemo } from "react";
import { useSubtitleAppearanceSetting } from "@/hooks/queries/subtitleAppearance";
import { computeSubtitleStyles } from "@/lib/subtitleAppearance";
import type { SubtitleAppearance, SubtitleStyles } from "@/lib/subtitleAppearance";

/** `local` is a look kept outside the profile's settings, which are then not read. */
export function useSubtitleAppearance(
  local?: SubtitleAppearance,
): SubtitleStyles & { settings: SubtitleAppearance } {
  const { appearance: saved } = useSubtitleAppearanceSetting({ enabled: local === undefined });
  const appearance = local ?? saved;
  const styles = useMemo(() => computeSubtitleStyles(appearance), [appearance]);

  return { settings: appearance, ...styles };
}
