import type { V2Result } from "@/api/v2/request";

type Capability = V2Result<"GET /api/v2/auth/keys/capability">;

/** Returning devices can sign in even while the server refuses all new setup. */
export function appCodesAvailable(query: { data?: Capability; isError?: boolean }) {
  return !query.isError && query.data?.state === "available" && query.data.app_codes === true;
}
