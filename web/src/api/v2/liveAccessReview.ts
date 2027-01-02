/**
 * The review of a save that changes who has which live channels. The server
 * refuses such a save with its review (409 live_access_review_required) and takes it
 * again with the review's token. `v2` asks the reviewer set here and repeats the
 * save, so every page that can make such a change shows the same review.
 */
import type { components } from "./schema";

export type LiveAccessReview = components["schemas"]["LiveAccessReview"];

/** The header a save carries its review's token in. */
export const LIVE_ACCESS_REVIEW_HEADER = "Silo-Live-Access-Review";

/** Shows a review and answers whether to save it. `changed` is set when another was approved and no longer holds. */
type Reviewer = (review: LiveAccessReview, changed: boolean) => Promise<boolean>;

interface Reviewing {
  ask: Reviewer;
  declined: () => string;
  /** The page shown now: a save's review is not shown on another. */
  page: () => unknown;
}

let reviewer: Reviewing | null = null;

/**
 * Sets what shows reviews, and returns how to take it back. `declined` is what a
 * save that was not wanted after all says.
 */
export function setLiveAccessReviewer(
  ask: Reviewer,
  declined: () => string,
  page: () => unknown = () => null,
): () => void {
  const next = { ask, declined, page };
  reviewer = next;
  return () => {
    if (reviewer === next) reviewer = null;
  };
}

/** A save the administrator read the review of and did not want. Nothing was saved. */
export class LiveAccessReviewDeclined extends Error {
  constructor(message: string) {
    super(message);
    this.name = "LiveAccessReviewDeclined";
  }
}

/** The review a refused save carries, if it was refused for want of one. */
export function liveAccessReviewOf(problemType: string, problem: object): LiveAccessReview | null {
  if (problemType !== "live_access_review_required") return null;
  return (problem as { live_access_review?: LiveAccessReview }).live_access_review ?? null;
}

/**
 * Runs `send` and, each time it is refused with a review, asks for it and sends
 * the approved review's token. `reviewOf` reads the review of a refusal.
 */
export async function sendReviewed<T>(
  send: (token: string | undefined) => Promise<T>,
  reviewOf: (error: unknown) => LiveAccessReview | null,
  /** The token of a review the page has shown itself. */
  shown?: string,
): Promise<T> {
  let token = shown;
  const from = reviewer?.page();
  for (;;) {
    try {
      return await send(token);
    } catch (error) {
      const review = reviewOf(error);
      if (!review || !reviewer) throw error;
      const { ask, declined, page } = reviewer;
      if (page() !== from || !(await ask(review, token !== undefined)))
        throw new LiveAccessReviewDeclined(declined());
      token = review.token;
    }
  }
}
