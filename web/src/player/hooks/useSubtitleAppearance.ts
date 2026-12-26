import { useMemo } from "react";
import { useSubtitleAppearanceSetting } from "@/hooks/queries/subtitleAppearance";
import { computeSubtitleStyles } from "@/lib/subtitleAppearance";
import type { SubtitleAppearance, SubtitleStyles } from "@/lib/subtitleAppearance";

export function useSubtitleAppearance(): SubtitleStyles & {
  settings: SubtitleAppearance;
} & Pick<ReturnType<typeof useSubtitleAppearanceSetting>, "canMove" | "save"> {
  const { appearance, canMove, save } = useSubtitleAppearanceSetting();
  const styles = useMemo(() => computeSubtitleStyles(appearance), [appearance]);

  return { settings: appearance, canMove, save, ...styles };
}
