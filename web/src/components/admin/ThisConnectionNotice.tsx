import { useQuery } from "@tanstack/react-query";
import { Info } from "lucide-react";
import { Link } from "react-router";

import { useT } from "@/i18n";
import { cn } from "@/lib/utils";
import { CONNECTION_QUERY_KEY, readPlaybackConnection } from "@/player/bandwidth-probe";

/**
 * Says, beside a remote and a local bitrate limit, which of the two the server
 * would apply to the browser reading the page. Shows nothing until the server
 * answers on this visit, on an error, and on a server that doesn't say.
 */
export function ThisConnectionNotice({ className }: { className?: string }) {
  const t = useT();
  const { data, isSuccess, isFetchedAfterMount } = useQuery({
    queryKey: CONNECTION_QUERY_KEY,
    queryFn: ({ signal }) => readPlaybackConnection(signal),
    staleTime: 0,
  });
  const location = isSuccess && isFetchedAfterMount ? data.stream_location : undefined;
  if (location !== "local" && location !== "remote") return null;
  return (
    <p className={cn("text-muted-foreground flex items-start gap-2 text-xs", className)}>
      <Info aria-hidden="true" className="text-info mt-px size-3.5 shrink-0" />
      <span>
        {t(
          location === "local"
            ? "web.admin.common.thisConnection.local"
            : "web.admin.common.thisConnection.remote",
          {
            link: (chunks) => (
              <Link
                to="/admin/history"
                className="text-foreground font-medium underline underline-offset-2"
              >
                {chunks}
              </Link>
            ),
          },
        )}
      </span>
    </p>
  );
}
