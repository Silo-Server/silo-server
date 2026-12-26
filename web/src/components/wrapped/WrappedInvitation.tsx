import { useEffect, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Dialog } from "@/components/ui/dialog";
import { useOnboardingState } from "@/hooks/queries/onboarding";
import { useOptionalAuth } from "@/hooks/useAuth";
import { useT, numberText } from "@/i18n";
import { InvitationCard, InvitationReminder } from "./InvitationCard";
import { WrappedContent } from "./WrappedLauncher";
import {
  dismissWrapped,
  invitationKey,
  invitationRequest,
  useWrappedAccess,
  type WrappedAccess,
} from "./wrappedAccess";

import type { ServerInvitationCopy } from "./SeasonalWrapped";

interface Props {
  year: number;
  admin?: ServerInvitationCopy;
  onReadingChange: (year: number | null) => void;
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

function Offer(props: Props & WrappedAccess) {
  const { year, admin, context, scope, onReadingChange } = props;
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
    staleTime: "static",
    gcTime: 0,
    retry: false,
  });
  const state = invitation.data?.state;
  const readyToShow = useReadyForInvitation(state === "prompt");
  if (!playing && (!state || state === "hidden")) return null;
  const title = admin
    ? admin.title(numberText(year))
    : t("web.wrapped.inviteTitle", { year: numberText(year) });
  const description = admin?.description ?? t("web.wrapped.inviteDescription");
  const watch = admin?.watch ?? t("web.wrapped.inviteWatch");
  function onWatch() {
    setPlaying(year);
    onReadingChange(year);
    dismissWrapped(client, props, server, year);
  }
  function onLater() {
    client.setQueryData(queryKey, { state: "reminder" });
  }
  function restoreFocus(event?: Event) {
    event?.preventDefault();
    if (!document.querySelector('[role="dialog"][data-state="open"]'))
      document.getElementById("main-content")?.focus({ preventScroll: true });
  }
  const copy = { title, description, watch, server, onWatch };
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
  function close() {
    setPlaying(null);
    onReadingChange(null);
  }
  if (state === "prompt") {
    if (!readyToShow) return null;
    return (
      <Dialog
        open
        onOpenChange={(open) => {
          if (!open) onLater();
        }}
      >
        <InvitationCard {...copy} onLater={onLater} onCloseAutoFocus={restoreFocus} />
      </Dialog>
    );
  }
  const reminder = (
    <InvitationReminder
      {...copy}
      onLater={() => {
        dismissWrapped(client, props, server, year);
        restoreFocus();
      }}
    />
  );
  return server ? reminder : <div className="page-shell clear-activity-button">{reminder}</div>;
}
