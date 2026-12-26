import { useId, useRef, useState } from "react";
import { ChevronDown } from "lucide-react";

import { ConfirmDialog } from "@/components/ConfirmDialog";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { useHasPendingSave } from "@/hooks/useUnsavedChanges";
import { useT } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";
import { AccessExplain } from "@/pages/admin-tv/access/AccessExplain";
import { SubjectCard } from "@/pages/admin-tv/access/SubjectCard";

export function ProfileTvAccessDialog({
  userId,
  profile,
  onClose,
  onCloseAutoFocus,
}: {
  userId: number;
  profile: { id: string; name: string };
  onClose: () => void;
  onCloseAutoFocus?: (event: Event) => void;
}) {
  const t = useT();
  const checkerId = useId();
  const title = useRef<HTMLHeadingElement>(null);
  const [checking, setChecking] = useState(false);
  const [dirty, setDirty] = useState(false);
  const [confirming, setConfirming] = useState(false);
  const saving = useHasPendingSave();
  const subject = { kind: "profile", userId: String(userId), profileId: profile.id } as const;

  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (open || saving) return;
        if (dirty) setConfirming(true);
        else onClose();
      }}
    >
      <DialogContent
        className={cn("sm:max-w-2xl", TOUCH_TARGETS)}
        aria-describedby={undefined}
        onOpenAutoFocus={(event) => {
          // Never focus the first permission’s Remove button when the list is cached.
          event.preventDefault();
          title.current?.focus();
        }}
        onCloseAutoFocus={onCloseAutoFocus}
      >
        <DialogHeader>
          <DialogTitle ref={title} tabIndex={-1} className="outline-none">
            {t("web.admin.tv.access.profileTitle", {
              label: t("web.tv.title"),
              name: profile.name,
            })}
          </DialogTitle>
        </DialogHeader>
        <SubjectCard subject={subject} onDirtyChange={setDirty} />
        {/* The server can only check saved permissions. Drop the previous answer during edits. */}
        <div className="space-y-2 border-t pt-3">
          <Button
            type="button"
            variant="ghost"
            disabled={dirty}
            aria-expanded={checking && !dirty}
            aria-controls={checkerId}
            onClick={() => setChecking(!checking)}
          >
            <ChevronDown
              className={cn("size-4", checking && !dirty && "rotate-180")}
              aria-hidden="true"
            />
            {t("web.admin.tv.access.explain.title")}
          </Button>
          <div id={checkerId} hidden={!checking || dirty}>
            {checking && !dirty && (
              <AccessExplain userId={subject.userId} profileId={subject.profileId} />
            )}
          </div>
        </div>
        <ConfirmDialog
          open={confirming}
          onOpenChange={setConfirming}
          title={t("web.shell.unsavedChanges.title")}
          description={t("web.shell.unsavedChanges.description")}
          confirmLabel={t("web.shell.unsavedChanges.discard")}
          variant="destructive"
          onConfirm={onClose}
        />
      </DialogContent>
    </Dialog>
  );
}
