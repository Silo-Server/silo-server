import { V2ProblemError, v2ErrorText } from "@/api/v2/request";
import type { components } from "@/api/v2/schema";
import { t } from "@/i18n";
import { formatTime } from "@/lib/datetime";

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

/** Whether a change was refused because the person closed the code dialog; the message says so. */
export function leftWithoutCode(error: unknown): error is V2ProblemError {
  return error instanceof V2ProblemError && error.problemType === "recent_second_factor_required";
}

/** Whether `text` only says that the person closed the code dialog: a note, not an error. */
export function isCanceledText(text: string): boolean {
  return text === t("web.auth.secondFactor.fresh.canceled");
}

/** Whether a 422 is about the request body member at `location`, such as `body.code`. */
export function refusesMember(error: unknown, location: string): boolean {
  return (
    error instanceof V2ProblemError &&
    error.status === 422 &&
    (error.problem.errors ?? []).some((entry) => entry.location === location)
  );
}

/** What the person who runs the server types there to reset an account's two-step sign-in. */
export const SECOND_FACTOR_RESET_COMMAND = "silo auth second-factor reset -user <name>";

// No step lasts longer than this. A later or past end means this device's
// clock is off, and then the time would only mislead.
const LONGEST_STEP_MS = 15 * 60_000;

/** The clock time a step ends, or null when it has ended or this device's clock is off. */
export function stepEndText(end: string | undefined): string | null {
  if (!end) return null;
  const left = Date.parse(end) - Date.now();
  return left > 0 && left <= LONGEST_STEP_MS ? formatTime(end) : null;
}

/** Why a right password can't sign in: the account's app and recovery codes are gone. */
export function secondFactorUnavailableText(): string {
  return t("web.auth.secondFactor.error.unavailable", { command: SECOND_FACTOR_RESET_COMMAND });
}

/** "Too many tries", with the time to try again when the server said. */
export function tooManyTriesText(retryAfterSeconds: number | null): string {
  return retryAfterSeconds
    ? t("web.auth.secondFactor.error.tooMany", {
        // The next whole minute: the time is shown without seconds.
        time: formatTime(Math.ceil((Date.now() + retryAfterSeconds * 1000) / 60_000) * 60_000),
      })
    : t("web.auth.secondFactor.error.tooManyLater");
}

/** What to tell a person whose code was not accepted; `other` is what else the account can answer with. */
export function secondFactorErrorText(
  error: unknown,
  method: SecondFactorMethod,
  other: readonly string[] = [],
): string {
  if (refusesMember(error, "body.code") || refusesMember(error, "body.second_factor.code")) {
    return method === "totp"
      ? t("web.auth.secondFactor.error.totpWrong")
      : t("web.auth.secondFactor.error.recoveryWrong");
  }
  if (error instanceof V2ProblemError && error.status === 429) {
    const wait = tooManyTriesText(error.retryAfterSeconds);
    // Recovery codes have a limit of their own.
    return method === "totp" && other.includes("recovery_code")
      ? `${wait} ${t("web.auth.secondFactor.error.recoveryMayWork")}`
      : wait;
  }
  return v2ErrorText(error, t("web.auth.secondFactor.error.unreachable"));
}
