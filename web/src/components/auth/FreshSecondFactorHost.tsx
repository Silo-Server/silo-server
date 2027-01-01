import { useEffect, useRef, useState, type ComponentType } from "react";
import { useAuth } from "@/hooks/useAuth";
import { registerFreshSecondFactorPrompt } from "@/lib/freshSecondFactor";

type DialogProps = { methods: readonly string[]; onClose: (accepted: boolean) => void };
type Asked = DialogProps & { Dialog: ComponentType<DialogProps> };

/**
 * Shows the dialog that a refused sensitive change waits for (see
 * lib/freshSecondFactor). Mounted once beside the routes, so it covers every
 * page and opens above any dialog the change was started from. The dialog's
 * code loads on first use.
 */
export function FreshSecondFactorHost() {
  const { user } = useAuth();
  const [asked, setAsked] = useState<Asked | null>(null);
  const settle = useRef<((accepted: boolean) => void) | null>(null);

  useEffect(() => {
    const unregister = registerFreshSecondFactorPrompt(async (methods, signal) => {
      const { default: Dialog } = await import("@/components/auth/FreshSecondFactorDialog");
      if (signal.aborted) return false;
      return new Promise<boolean>((resolve) => {
        const onClose = (accepted: boolean) => {
          settle.current = null;
          signal.removeEventListener("abort", dismiss);
          setAsked(null);
          resolve(accepted);
        };
        const dismiss = () => onClose(false);
        signal.addEventListener("abort", dismiss, { once: true });
        settle.current = onClose;
        setAsked({ methods, onClose, Dialog });
      });
    });
    return () => {
      unregister();
      settle.current?.(false);
    };
  }, []);

  // A sign-out or another account takes the question away.
  const userId = user?.id ?? null;
  useEffect(() => () => settle.current?.(false), [userId]);

  return asked ? <asked.Dialog methods={asked.methods} onClose={asked.onClose} /> : null;
}
