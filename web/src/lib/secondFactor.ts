import { V2ProblemError, v2ErrorText } from "@/api/v2/request";
import type { components } from "@/api/v2/schema";
import { t } from "@/i18n";

/** A code from the authenticator app, or a recovery code. */
export type SecondFactorAnswer = components["schemas"]["SecondFactorAnswer"];
export type SecondFactorMethod = SecondFactorAnswer["method"];

// The first digit of each decimal-digit run an Arabic, Persian or Hindi
// keyboard types. Full-width digits are folded by NFKC.
const DIGIT_ZEROS = [0x0660, 0x06f0, 0x0966];

/** A typed or pasted code without its spaces and dashes, in the digits the server reads. */
export function compactCode(value: string): string {
  return Array.from(value.normalize("NFKC"))
    .map((char) => {
      const zero = DIGIT_ZEROS.find((start) => {
        const offset = char.charCodeAt(0) - start;
        return offset >= 0 && offset <= 9;
      });
      return zero === undefined ? char : String(char.charCodeAt(0) - zero);
    })
    .join("")
    .replace(/[\s\p{Dash}\p{Cf}]/gu, "");
}

/** Whether the text is a whole code from an authenticator app. */
export function isTotpCode(compact: string): boolean {
  return /^\d{6}$/.test(compact);
}

/** The `second_factor` member of a `second_factor_required` problem, or null for any other error. */
export function secondFactorChallenge(error: unknown) {
  if (!(error instanceof V2ProblemError) || error.problemType !== "second_factor_required") {
    return null;
  }
  return error.problem.second_factor ?? null;
}

/** Whether a 422 is about the request body member at `location`, such as `body.code`. */
export function refusesMember(error: unknown, location: string): boolean {
  return (
    error instanceof V2ProblemError &&
    error.status === 422 &&
    (error.problem.errors ?? []).some((entry) => entry.location === location)
  );
}

/** "Too many tries", with how long to wait when the server said. */
export function tooManyTriesText(retryAfterSeconds: number | null): string {
  return retryAfterSeconds
    ? t("web.auth.secondFactor.error.tooMany", {
        minutes: Math.max(1, Math.ceil(retryAfterSeconds / 60)),
      })
    : t("web.auth.secondFactor.error.tooManyLater");
}

/** What to tell a person whose code was not accepted. */
export function secondFactorErrorText(error: unknown, method: SecondFactorMethod): string {
  if (refusesMember(error, "body.code") || refusesMember(error, "body.second_factor.code")) {
    return method === "totp"
      ? t("web.auth.secondFactor.error.totpWrong")
      : t("web.auth.secondFactor.error.recoveryWrong");
  }
  if (error instanceof V2ProblemError && error.status === 429) {
    return tooManyTriesText(error.retryAfterSeconds);
  }
  return v2ErrorText(error, t("web.auth.secondFactor.error.unreachable"));
}
