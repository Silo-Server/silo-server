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
  onCloseAutoFocus: (event: Event) => void;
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
          <button type="button" className="wr-invite-watch" onClick={onWatch}>
            <Play aria-hidden fill="currentColor" />
            <span>{watch}</span>
          </button>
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
