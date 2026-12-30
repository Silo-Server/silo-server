import { useQueryClient } from "@tanstack/react-query";
import { v2, V2ProblemError } from "@/api/v2/request";
import { SecondFactorStep } from "@/components/auth/SecondFactorStep";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { secondFactorKeys } from "@/hooks/queries/secondFactor";
import { useUnmountSignal } from "@/hooks/useUnmountSignal";
import { useT } from "@/i18n";

/** Asks for a code before a sensitive change; `onClose(true)` once the server accepted one. */
export default function FreshSecondFactorDialog({
  methods,
  onClose,
}: {
  methods: readonly string[];
  onClose: (accepted: boolean) => void;
}) {
  const t = useT();
  const client = useQueryClient();
  const unmountSignal = useUnmountSignal();

  return (
    <Dialog open onOpenChange={(open) => !open && onClose(false)}>
      <DialogContent className="sm:max-w-sm">
        <DialogHeader>
          <DialogTitle>{t("web.auth.secondFactor.fresh.title")}</DialogTitle>
          <DialogDescription>{t("web.auth.secondFactor.fresh.description")}</DialogDescription>
        </DialogHeader>
        <SecondFactorStep
          methods={methods}
          cancelLabel={t("common.cancel")}
          onCancel={() => onClose(false)}
          onAnswer={async (answer) => {
            const signal = unmountSignal();
            try {
              await v2("POST /api/v2/account/second-factor/verify", { body: answer, signal });
            } catch (error) {
              // 409: two-step sign-in was turned off meanwhile, so no code is needed any more.
              if (!(error instanceof V2ProblemError && error.problemType === "conflict"))
                throw error;
            } finally {
              // The answer may have used up a recovery code, and no code is needed for a while.
              void client.invalidateQueries({ queryKey: secondFactorKeys.account });
            }
            // Closed while the code was being checked: the person called it off.
            if (!signal?.aborted) onClose(true);
          }}
        />
      </DialogContent>
    </Dialog>
  );
}
