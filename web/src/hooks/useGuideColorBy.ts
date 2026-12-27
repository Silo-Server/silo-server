import { useState } from "react";

import type { GuideColorBy } from "@/lib/tv/guideColor";
import { readGuideColorBy, rememberGuideColorBy } from "@/lib/tv/guideView";

/**
 * What the guide's program cells are tinted by, and the way to choose: by
 * type, until a viewer chooses otherwise. Their choice is kept for the
 * profile and always stands.
 */
export function useGuideColorBy(profileId: string | null) {
  const [chosen, setChosen] = useState(() => readGuideColorBy(profileId));
  return {
    colorBy: chosen ?? ("type" satisfies GuideColorBy),
    choose: (next: GuideColorBy) => {
      setChosen(next);
      rememberGuideColorBy(profileId, next);
    },
  };
}
