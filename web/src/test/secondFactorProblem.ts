import { V2ProblemError } from "@/api/v2/request";

/** A two-step sign-in refusal as `v2()` throws it. */
export function refusal(
  status: number,
  id: string,
  members: Record<string, unknown> = {},
  retryAfterSeconds: number | null = null,
) {
  return new V2ProblemError(
    "test",
    {
      type: `https://siloserver.org/docs/api/v2/problems/${id}`,
      title: id,
      status,
      ...members,
    } as ConstructorParameters<typeof V2ProblemError>[1],
    retryAfterSeconds,
  );
}

/** The 422 for one refused request member, such as `body.code`. */
export const refusedMember = (location: string) =>
  refusal(422, "validation_failed", { errors: [{ location, message: "refused" }] });
