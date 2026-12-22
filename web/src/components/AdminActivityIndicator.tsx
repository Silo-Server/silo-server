import { lazy, Suspense } from "react";

import { LocalErrorBoundary } from "@/components/LocalErrorBoundary";
import type { ServerActivityProps } from "@/components/ServerActivity";

// Only admins see the activity indicator, so everyone else skips downloading it.
const ServerActivity = lazy(() => import("@/components/ServerActivity"));

/**
 * The server activity button outside the admin area, lazily loaded and hidden
 * while nothing is running. It wraps every page, so a chunk that fails to load
 * leaves the indicator out instead of breaking the page.
 */
export default function AdminActivityIndicator(props: Omit<ServerActivityProps, "hideWhenEmpty">) {
  return (
    <LocalErrorBoundary>
      <Suspense fallback={null}>
        <ServerActivity hideWhenEmpty {...props} />
      </Suspense>
    </LocalErrorBoundary>
  );
}
