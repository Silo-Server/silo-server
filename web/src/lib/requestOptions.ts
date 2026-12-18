import type { Translate } from "@/i18n";
import type { MediaRequest, RequestOptionOffer, RequestOptionsToSend } from "@/api/types";

export type RequestOptionPicks = Record<string, string>;

/** Undefined means no settings. Null blocks submission until every choice is valid. */
export function requestOptionsToSend(
  offer: RequestOptionOffer | undefined,
  picks: RequestOptionPicks,
): RequestOptionsToSend | null | undefined {
  if (Object.keys(picks).some((key) => !offer?.options.some((option) => option.key === key)))
    return null;
  if (!offer?.options.length) {
    // Approvals of read-only choices still need the token we just reviewed.
    return offer?.offer ? { options_offer: offer.offer, options: {} } : undefined;
  }
  if (!offer.offer) return null;
  const options: Record<string, string> = {};
  for (const option of offer.options) {
    const value = picks[option.key] ?? option.default;
    if (!value || !option.choices.some((choice) => choice.value === value)) return null;
    options[option.key] = value;
  }
  return { options, options_offer: offer.offer };
}

/** The account list includes other household profiles. Only the original
 * requesting profile can revise a pending selection. */
export function canEditRequestOptions(
  request: Pick<
    MediaRequest,
    "status" | "outcome" | "requested_by_user_id" | "requested_by_profile_id" | "targets"
  >,
  userId?: number,
  profileId?: string,
): boolean {
  return (
    request.status === "pending" &&
    request.outcome === "active" &&
    !request.targets?.length &&
    !!userId &&
    request.requested_by_user_id === userId &&
    !!profileId &&
    request.requested_by_profile_id === profileId
  );
}

export function requestOptionSummary(choices: NonNullable<MediaRequest["options"]>): string {
  return choices
    .map((choice) =>
      [choice.destination, choice.label, choice.value_label].filter(Boolean).join(" · "),
    )
    .join(" / ");
}

/** Standard alone adds nothing to the title button. A sole 4K offer can
 * still be different from the server's automatic plan. */
export function canChooseRequestVersion(versions: RequestOptionOffer["versions"]): boolean {
  return versions?.some(({ version }) => version === "uhd" || version === "both") ?? false;
}

// Request keys are opaque. Only the built-in captions and numbered placeholders
// have known meanings. A profile named “Folder 1” is still a profile name.
export function requestFieldLabel(t: Translate, label: string) {
  if (label === "Quality profile") return t("web.requests.options.qualityProfile");
  if (label === "Library folder") return t("requests.plan.libraryFolder");
  return label;
}
