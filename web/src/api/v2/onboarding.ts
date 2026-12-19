import { t } from "@/i18n";
import {
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { v2, type V2Body, type V2Result } from "./request";

export type OnboardingProgressInput = V2Body<"PUT /api/v2/onboarding/progress">;
export function requireOnboardingAuthority(context: ProfileRequestContextSnapshot) {
  if (!isCapturedProfileAuthorityActive(context)) throw new StaleApiRequestContextError();
}
export async function readOnboardingState(context: ProfileRequestContextSnapshot) {
  requireOnboardingAuthority(context);
  let etag = "";
  const state = await v2("GET /api/v2/onboarding/state", {
    profileContext: context,
    onResponse: (r) => {
      etag = r.headers.get("ETag") ?? "";
    },
  });
  requireOnboardingAuthority(context);
  if (!etag) throw new Error(t("web.common.errors.onboardingStateNoRevision"));
  return { state, etag };
}
export async function readOnboardingFlow(context: ProfileRequestContextSnapshot) {
  requireOnboardingAuthority(context);
  const flow = await v2("GET /api/v2/onboarding/flow", {
    profileContext: context,
    query: { surface: "web" },
  });
  requireOnboardingAuthority(context);
  return flow;
}

/** One mounted tour advances only from acknowledged revisions. A failed or
 * uncertain write stops the sequence; reloading starts from canonical state. */
export function createOnboardingWriter(context: ProfileRequestContextSnapshot) {
  let etag: string | undefined;
  let inFlight = false;
  let stopped = false;
  return async (body: OnboardingProgressInput) => {
    requireOnboardingAuthority(context);
    if (stopped) throw new Error(t("web.common.errors.onboardingReloadTour"));
    if (inFlight) throw new Error(t("web.common.errors.onboardingStillSaving"));
    inFlight = true;
    try {
      etag ??= (await readOnboardingState(context)).etag;
      let nextTag = "";
      const state = await v2("PUT /api/v2/onboarding/progress", {
        body,
        profileContext: context,
        retryAuthentication: false,
        headers: { "If-Match": etag },
        onResponse: (r) => {
          nextTag = r.headers.get("ETag") ?? "";
        },
      });
      requireOnboardingAuthority(context);
      if (!nextTag) throw new Error(t("web.common.errors.onboardingProgressNoRevision"));
      etag = nextTag;
      return state;
    } catch (error) {
      stopped = true;
      throw error;
    } finally {
      inFlight = false;
    }
  };
}

export type OnboardingFlow = V2Result<"GET /api/v2/onboarding/flow">;
export type OnboardingStep = OnboardingFlow["steps"][number];
export type OnboardingStepLink = NonNullable<OnboardingStep["links"]>[number];

export type OnboardingState = V2Result<"GET /api/v2/onboarding/state">;
export type OnboardingCapabilities = V2Result<"GET /api/v2/onboarding/capabilities">;
export type OnboardingTask = V2Result<"GET /api/v2/onboarding/tasks">["tasks"][number];
export type OnboardingTaskState = OnboardingTask["state"];
export type OnboardingSheetAction = NonNullable<OnboardingStep["actions"]>[number];

export async function readOnboardingCapabilities(context: ProfileRequestContextSnapshot) {
  requireOnboardingAuthority(context);
  const capabilities = await v2("GET /api/v2/onboarding/capabilities", {
    profileContext: context,
  });
  requireOnboardingAuthority(context);
  return capabilities;
}

/** The one-sheet introduction; ask only when capabilities report compact_flow. */
export async function readCompactOnboardingFlow(context: ProfileRequestContextSnapshot) {
  requireOnboardingAuthority(context);
  const flow = await v2("GET /api/v2/onboarding/flow", {
    profileContext: context,
    query: { surface: "web", format: "compact" },
  });
  requireOnboardingAuthority(context);
  return flow;
}

export async function listOnboardingTasks(context: ProfileRequestContextSnapshot) {
  requireOnboardingAuthority(context);
  const { tasks } = await v2("GET /api/v2/onboarding/tasks", { profileContext: context });
  requireOnboardingAuthority(context);
  return tasks;
}

/** Records a task state. The server keeps a stronger stored state and answers with it. */
export async function writeOnboardingTask(
  context: ProfileRequestContextSnapshot,
  id: string,
  state: OnboardingTaskState,
) {
  requireOnboardingAuthority(context);
  const task = await v2("PUT /api/v2/onboarding/tasks/{id}", {
    path: { id },
    body: { state, surface: "web" },
    profileContext: context,
  });
  requireOnboardingAuthority(context);
  return task;
}
