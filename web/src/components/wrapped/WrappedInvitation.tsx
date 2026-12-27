import { useEffect, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Dialog } from "@/components/ui/dialog";
import { useOnboardingState } from "@/hooks/queries/onboarding";
import { useOptionalAuth } from "@/hooks/useAuth";
import { useT, numberText } from "@/i18n";
import { InvitationCard } from "./InvitationCard";
import { WrappedContent } from "./WrappedLauncher";
import {
  invitationKey,
  invitationRequest,
  useWrappedAccess,
  type WrappedAccess,
} from "./wrappedAccess";
import type { ServerInvitationCopy } from "./SeasonalWrapped";

interface Props {
  year: number;
  admin?: ServerInvitationCopy;
  onOpenYearChange: (year: number | null) => void;
}

export default function WrappedInvitation(props: Props) {
  const auth = useOptionalAuth();
  const profileId = auth?.isImpersonating ? undefined : auth?.profile?.id;
  const onboarding = useOnboardingState({ enabled: !!profileId && !props.admin });
  const ready = !!props.admin || (onboarding.isSuccess && onboarding.data.done);
  const access = useWrappedAccess(ready ? profileId : undefined, !!props.admin);
  if (!access || (!props.admin && !access.invitations)) return null;
  return (
    <Offer key={JSON.stringify([access.scope, !!props.admin, props.year])} {...props} {...access} />
  );
}

function blocked() {
  return (
    document.hidden ||
    !!document.fullscreenElement ||
    !!document.querySelector(
      '[role="dialog"], [role="alertdialog"], dialog[open], [role="menu"], [role="listbox"]',
    )
  );
}

// Wait once before claiming and again after winning the prompt. Disconnect
// before showing it so our own dialog never blocks the invitation.
function useReadyForInvitation(enabled = true) {
  const [ready, setReady] = useState(false);
  useEffect(() => {
    if (!enabled || ready) return;
    const observer = new MutationObserver(check);
    function check() {
      if (!blocked()) {
        stop();
        setReady(true);
      } else if (!document.hidden) {
        observer.observe(document.body, {
          childList: true,
          subtree: true,
          attributeFilter: ["open", "role"],
        });
      }
    }
    const timer = window.setTimeout(check, 0);
    document.addEventListener("visibilitychange", check);
    document.addEventListener("fullscreenchange", check);
    function stop() {
      clearTimeout(timer);
      observer.disconnect();
      document.removeEventListener("visibilitychange", check);
      document.removeEventListener("fullscreenchange", check);
    }
    return stop;
  }, [enabled, ready]);
  return ready;
}

function Offer({ year, admin, context, scope, onOpenYearChange }: Props & WrappedAccess) {
  const server = !!admin;
  const client = useQueryClient();
  const t = useT();
  const [playing, setPlaying] = useState<number | null>(null);
  const readyToClaim = useReadyForInvitation();
  const queryKey = invitationKey(scope, server, year);
  const invitation = useQuery({
    queryKey,
    enabled: readyToClaim,
    queryFn: () => invitationRequest(context, server, year, "claim"),
    // The server awards one prompt. Keep it if the page behind remounts this,
    // because asking again would hide the invitation for good.
    staleTime: "static",
    gcTime: Infinity,
    retry: false,
  });
  const state = invitation.data?.state;
  const readyToShow = useReadyForInvitation(state === "prompt");
  useEffect(() => {
    if (state === "prompt") onOpenYearChange(year);
  }, [state, year, onOpenYearChange]);
  function hide() {
    client.setQueryData(queryKey, { state: "hidden" });
  }
  function onWatch() {
    setPlaying(year);
    hide();
  }
  function close() {
    setPlaying(null);
    onOpenYearChange(null);
  }
  function later() {
    hide();
    onOpenYearChange(null);
  }
  function restoreFocus(event: Event) {
    event.preventDefault();
    if (!document.querySelector('[role="dialog"][data-state="open"]'))
      document.getElementById("main-content")?.focus({ preventScroll: true });
  }
  if (playing !== null) {
    return (
      <Dialog
        open
        onOpenChange={(open) => {
          if (!open) close();
        }}
      >
        <WrappedContent
          context={context}
          scope={scope}
          serverTitle={admin?.storyTitle}
          year={playing}
          setYear={(value) => {
            if (value === null) close();
            else setPlaying(value);
          }}
          onCloseAutoFocus={restoreFocus}
        />
      </Dialog>
    );
  }
  if (state !== "prompt" || !readyToShow) return null;
  const yearLabel = numberText(year);
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) later();
      }}
    >
      <InvitationCard
        title={admin ? admin.title(yearLabel) : t("web.wrapped.inviteTitle", { year: yearLabel })}
        description={admin?.description ?? t("web.wrapped.inviteDescription")}
        watch={admin?.watch ?? t("web.wrapped.inviteWatch")}
        server={server}
        onWatch={onWatch}
        onLater={later}
        onCloseAutoFocus={restoreFocus}
      />
    </Dialog>
  );
}
