import { useCallback, useEffect, useRef } from "react";
import { leaveParty, PartyGuestError, seatEndReason } from "@/api/v2/partyGuest";
import { addLeaving, loadLeaving, removeLeaving } from "@/lib/partyGuestSeat";

const FIRST_RETRY_MS = 5_000;
const MAX_RETRY_MS = 60_000;

/**
 * Gives up places in parties. The guest is out at once; the server is told
 * until it answers, also after a reload, because the place stays taken until
 * then. Only the given pass is used, so a place taken since is never touched.
 */
export function useLeaveParty(): (pass: string) => void {
  const unfinished = useRef(new Set<string>());
  const sendRef = useRef(() => {});

  useEffect(() => {
    let timer: number | undefined;
    let wait = FIRST_RETRY_MS;
    let stopped = false;
    const sending = new Set<string>();

    async function tell(pass: string) {
      sending.add(pass);
      try {
        await leaveParty(pass);
      } catch (error) {
        // Any other answer, such as a proxy's own page, says nothing about the place.
        const fromSilo = error instanceof PartyGuestError && error.type !== "";
        if (!fromSilo || seatEndReason(error) === null) return;
      } finally {
        sending.delete(pass);
      }
      unfinished.current.delete(pass);
      removeLeaving(pass);
    }

    async function send() {
      // Also those of a tab that closed since.
      for (const pass of loadLeaving()) unfinished.current.add(pass);
      const waiting = [...unfinished.current].filter((pass) => !sending.has(pass));
      if (waiting.length === 0) return;
      await Promise.all(waiting.map(tell));
      if (stopped || unfinished.current.size === 0) return;
      window.clearTimeout(timer);
      timer = window.setTimeout(() => void send(), wait);
      wait = Math.min(wait * 2, MAX_RETRY_MS);
    }

    const sendNow = () => {
      wait = FIRST_RETRY_MS;
      void send();
    };
    sendRef.current = sendNow;
    sendNow();
    window.addEventListener("online", sendNow);
    // Another tab may have left a party and closed.
    window.addEventListener("storage", sendNow);
    return () => {
      stopped = true;
      window.clearTimeout(timer);
      window.removeEventListener("online", sendNow);
      window.removeEventListener("storage", sendNow);
    };
  }, []);

  return useCallback((pass: string) => {
    addLeaving(pass);
    unfinished.current.add(pass);
    sendRef.current();
  }, []);
}
