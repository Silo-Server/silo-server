import { Suspense, useState, type ComponentProps } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { Clapperboard } from "lucide-react";
import { dismissWrapped, useWrappedAccess, type WrappedAccess } from "./wrappedAccess";
import { wrappedSeason } from "./wrappedSeason";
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

export function WrappedLauncher({
  serverTitle,
  serverInvitations = false,
}: {
  serverTitle?: string;
  serverInvitations?: boolean;
}) {
  const { profile } = useAuth();
  const access = useWrappedAccess(profile?.id, serverTitle !== undefined);
  if (!access) return null;
  return (
    <WrappedDialog
      key={access.scope}
      {...access}
      serverTitle={serverTitle}
      invitations={serverTitle !== undefined ? serverInvitations : access.invitations}
    />
  );
}

function WrappedDialog(props: WrappedAccess & { serverTitle?: string; invitations: boolean }) {
  const t = useT();
  const client = useQueryClient();
  const [year, setYear] = useState<number | null>(null);
  return (
    <Dialog
      open={year !== null}
      onOpenChange={(open) => {
        const season = wrappedSeason();
        if (open && season && props.invitations)
          dismissWrapped(client, props, props.serverTitle !== undefined, season);
        setYear(open ? (season ?? new Date().getFullYear()) : null);
      }}
    >
      <DialogTrigger asChild>
        <Button
          type="button"
          variant="outline"
          size="sm"
          className="wr-launch h-auto min-h-9 max-w-full whitespace-normal"
        >
          <Clapperboard aria-hidden />
          {props.serverTitle ?? t("web.wrapped.title")}
        </Button>
      </DialogTrigger>
      <WrappedContent {...props} year={year} setYear={setYear} />
    </Dialog>
  );
}

export function WrappedContent({
  context,
  scope,
  serverTitle,
  year,
  setYear,
  onCloseAutoFocus,
}: WrappedAccess & {
  serverTitle?: string;
  year: number | null;
  setYear: (year: number | null) => void;
  onCloseAutoFocus?: (event: Event) => void;
}) {
  const t = useT();
  const title = serverTitle ?? t("web.wrapped.title");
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
    <DialogContent
      onCloseAutoFocus={onCloseAutoFocus}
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
  );
}
