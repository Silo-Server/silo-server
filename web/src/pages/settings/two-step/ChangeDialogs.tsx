import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";

import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { V2ProblemError } from "@/api/v2/request";
import {
  rereadAccountSecondFactor,
  useRegenerateRecoveryCodes,
  useRemoveTOTP,
} from "@/hooks/queries/secondFactor";
import { useT } from "@/i18n";
import { PasswordAndCode } from "./PasswordAndCode";
import { RecoveryCodes } from "./RecoveryCodes";

/** Replaces the account's recovery codes and shows the new ones. */
export function NewCodesDialog({ onClose }: { onClose: () => void }) {
  const t = useT();
  const regenerate = useRegenerateRecoveryCodes();
  const [codes, setCodes] = useState<string[] | null>(null);
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open && !codes && !regenerate.isPending) onClose();
      }}
    >
      <DialogContent showCloseButton={!codes}>
        {codes ? (
          <RecoveryCodes codes={codes} onDone={onClose} />
        ) : (
          <>
            <DialogHeader>
              <DialogTitle>{t("web.settings.twoStep.newCodes")}</DialogTitle>
              <DialogDescription>
                {t("web.settings.twoStep.newCodesDialog.description")}
              </DialogDescription>
            </DialogHeader>
            <PasswordAndCode
              submitLabel={t("web.ui.continue")}
              onCancel={() => {
                // An answer on its way holds the only copy of the new codes.
                if (!regenerate.isPending) onClose();
              }}
              run={async (proof) => {
                setCodes((await regenerate.mutateAsync(proof)).recovery_codes);
              }}
            />
          </>
        )}
      </DialogContent>
    </Dialog>
  );
}

/** Turns two-step sign-in off, so the password alone signs in again. */
export function TurnOffDialog({ onClose }: { onClose: () => void }) {
  const t = useT();
  const client = useQueryClient();
  const remove = useRemoveTOTP();
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open && !remove.isPending) onClose();
      }}
    >
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{t("web.settings.twoStep.turnOffDialog.title")}</DialogTitle>
          <DialogDescription>
            {t("web.settings.twoStep.turnOffDialog.description")}
          </DialogDescription>
        </DialogHeader>
        <PasswordAndCode
          destructive
          submitLabel={t("web.settings.twoStep.turnOff")}
          onCancel={() => {
            if (!remove.isPending) onClose();
          }}
          run={async (proof) => {
            try {
              await remove.mutateAsync(proof);
            } catch (error) {
              // 409 conflict: off already, from another tab or an earlier try whose answer was lost.
              const alreadyOff =
                error instanceof V2ProblemError &&
                error.problemType === "conflict" &&
                (await rereadAccountSecondFactor(client))?.enrolled === false;
              if (!alreadyOff) throw error;
            }
            toast.success(t("web.settings.twoStep.done.off"));
            onClose();
          }}
        />
      </DialogContent>
    </Dialog>
  );
}
