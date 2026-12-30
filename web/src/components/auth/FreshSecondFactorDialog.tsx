import { useEffect, useRef } from "react";
import { v2, V2ProblemError } from "@/api/v2/request";
import { SecondFactorStep } from "@/components/auth/SecondFactorStep";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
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
  const lifetime = useRef<AbortController | null>(null);
  useEffect(() => {
    const controller = new AbortController();
    lifetime.current = controller;
    return () => controller.abort();
  }, []);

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
            const signal = lifetime.current?.signal;
            try {
              await v2("POST /api/v2/account/second-factor/verify", { body: answer, signal });
            } catch (error) {
              // 409: two-step sign-in was turned off meanwhile, so no code is needed any more.
              if (!(error instanceof V2ProblemError && error.problemType === "conflict"))
                throw error;
            }
            // Closed while the code was being checked: the person called it off.
            if (!signal?.aborted) onClose(true);
          }}
        />
      </DialogContent>
    </Dialog>
  );
}
