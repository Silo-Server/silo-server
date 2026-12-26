import { Play, X } from "lucide-react";
import { DialogClose, DialogContent, DialogDescription, DialogTitle } from "@/components/ui/dialog";
import { useT } from "@/i18n";
import { Reel } from "./WrappedReel";
import "./wrappedBrand.css";
import "./invitation.css";

interface InvitationProps {
  title: string;
  description: string;
  watch: string;
  onWatch: () => void;
  onLater: () => void;
  server: boolean;
  onCloseAutoFocus?: (event: Event) => void;
}

function WatchButton({ watch, onWatch }: Pick<InvitationProps, "watch" | "onWatch">) {
  return (
    <button type="button" className="wr-invite-watch" onClick={onWatch}>
      <Play aria-hidden fill="currentColor" />
      <span>{watch}</span>
    </button>
  );
}

export function InvitationCard({
  title,
  description,
  watch,
  onWatch,
  onLater,
  server,
  onCloseAutoFocus,
}: InvitationProps) {
  const t = useT();
  return (
    <DialogContent
      className="wr-invite wr-invite-card"
      data-server={server}
      showCloseButton={false}
      onCloseAutoFocus={onCloseAutoFocus}
    >
      <div className="wr-invite-art" aria-hidden>
        <Reel />
      </div>
      <div className="wr-invite-copy">
        <DialogTitle>{title}</DialogTitle>
        <DialogDescription>{description}</DialogDescription>
        <div className="wr-invite-actions">
          <WatchButton watch={watch} onWatch={onWatch} />
          <button type="button" onClick={onLater}>
            {t("web.wrapped.inviteLater")}
          </button>
        </div>
      </div>
      <DialogClose className="wr-invite-close" aria-label={t("web.ui.close")}>
        <X aria-hidden />
      </DialogClose>
    </DialogContent>
  );
}

export function InvitationReminder({ title, watch, onWatch, onLater, server }: InvitationProps) {
  const t = useT();
  const dismiss = t("web.wrapped.inviteDismiss");
  return (
    <div className="wr-invite wr-reminder" data-server={server}>
      <Reel />
      <strong>{title}</strong>
      <WatchButton watch={watch} onWatch={onWatch} />
      <button
        type="button"
        className="wr-invite-close"
        onClick={onLater}
        aria-label={dismiss}
        title={dismiss}
      >
        <X aria-hidden />
      </button>
    </div>
  );
}
