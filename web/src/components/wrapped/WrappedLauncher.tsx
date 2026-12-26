import { Suspense, useState, type ComponentProps } from "react";
import { useQuery } from "@tanstack/react-query";
import { Clapperboard } from "lucide-react";

import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { v2 } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogTitle,
  DialogTrigger,
} from "@/components/ui/dialog";
import { useAuth } from "@/hooks/useAuth";
import { lazyWithExtraMessages, useT } from "@/i18n";
import { deviceTimeZone } from "@/lib/datetime";
import type WrappedStory from "./WrappedStory";

const PersonalWrapped = lazyWithExtraMessages(() => import("./PersonalWrapped"));
const ServerWrapped = lazyWithExtraMessages(() => import("@/pages/admin-insights/ServerWrapped"));

export type WrappedControls = Omit<
  ComponentProps<typeof WrappedStory>,
  "report" | "server" | "error" | "onRetry"
>;

export function WrappedLauncher({ serverTitle }: { serverTitle?: string }) {
  const server = serverTitle !== undefined;
  const { profile } = useAuth();
  const context = captureProfileRequestContext();
  const scope = JSON.stringify([
    context?.serverOrigin,
    context?.authContextVersion,
    context?.profileId,
    context?.profileTokenGeneration,
  ]);
  const capability = useQuery({
    queryKey: ["wrapped-capabilities", scope],
    enabled: !server && !!context && context.profileId === profile?.id,
    queryFn: async ({ signal }) => {
      if (!context || !isCapturedProfileAuthorityActive(context))
        throw new StaleApiRequestContextError();
      const result = await v2("GET /api/v2/history/wrapped/capabilities", {
        profileContext: context,
        signal,
      });
      if (!isCapturedProfileAuthorityActive(context)) throw new StaleApiRequestContextError();
      return result;
    },
    retry: false,
  });
  if (!context || context.profileId !== profile?.id) return null;
  if (
    !server &&
    (capability.isError || capability.data?.state !== "available" || !capability.data.allowed)
  ) {
    return null;
  }
  return <WrappedDialog key={scope} scope={scope} context={context} serverTitle={serverTitle} />;
}

function WrappedDialog({
  scope,
  context,
  serverTitle,
}: {
  scope: string;
  context: ProfileRequestContextSnapshot;
  serverTitle?: string;
}) {
  const t = useT();
  const title = serverTitle ?? t("web.wrapped.title");
  const [year, setYear] = useState<number | null>(null);
  const controls =
    year === null
      ? null
      : {
          year,
          currentYear: new Date().getFullYear(),
          tz: deviceTimeZone(),
          onYearChange: setYear,
          onClose: () => setYear(null),
        };
  return (
    <Dialog
      open={year !== null}
      onOpenChange={(open) => setYear(open ? new Date().getFullYear() : null)}
    >
      <DialogTrigger asChild>
        <Button
          type="button"
          variant="outline"
          size="sm"
          className="h-auto min-h-9 max-w-full whitespace-normal"
        >
          <Clapperboard aria-hidden />
          {title}
        </Button>
      </DialogTrigger>
      <DialogContent
        showCloseButton={false}
        aria-describedby={undefined}
        className="block h-dvh max-h-dvh w-full max-w-none rounded-none border-0 p-0 sm:max-w-none"
      >
        <DialogTitle className="sr-only">{title}</DialogTitle>
        {controls && (
          <Suspense
            fallback={
              <div className="flex items-center justify-between gap-2 p-6">
                <p role="status">{t("web.ui.loading")}</p>
                <DialogClose asChild>
                  <Button variant="outline">{t("web.ui.close")}</Button>
                </DialogClose>
              </div>
            }
          >
            {serverTitle !== undefined ? (
              <ServerWrapped {...controls} />
            ) : (
              <PersonalWrapped {...controls} context={context} scope={scope} />
            )}
          </Suspense>
        )}
      </DialogContent>
    </Dialog>
  );
}
