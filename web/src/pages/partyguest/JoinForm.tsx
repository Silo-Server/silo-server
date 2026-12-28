import { useEffect, useRef, useState, type FormEvent } from "react";
import {
  claimInvite,
  lookupInvite,
  PartyGuestError,
  readGuestSession,
  seatEndReason,
  type PartyInvite,
} from "@/api/v2/partyGuest";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { RouteLoading } from "@/components/RouteLoading";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { useT, type MessageKey } from "@/i18n";
import {
  clearClaim,
  loadClaim,
  loadSeat,
  newGuestPass,
  saveClaim,
  type PartyGuestSeat,
} from "@/lib/partyGuestSeat";
import { GuestCard } from "./GuestCard";

const NAME_MAX = 40;

type Stage =
  | { kind: "loading" }
  | { kind: "form"; invite: PartyInvite }
  /** `seat` is the place this browser still holds in another party. */
  | { kind: "invalid"; seat: PartyGuestSeat | null }
  | { kind: "unreachable" };

type FormError = "name" | "failed" | "busy" | "full";

const JOIN_ERRORS: Record<Exclude<FormError, "name">, MessageKey> = {
  failed: "web.partyGuest.join.failed",
  busy: "web.partyGuest.join.busy",
  full: "web.partyGuest.join.full",
};

/** What the server would store of this name: trimmed, without control characters. */
function cleanName(name: string): string {
  return name.replace(/\p{Cc}/gu, "").trim();
}

/** Rejects when the server did not say: the place may still be there. */
async function holdsLivePlace(seat: PartyGuestSeat): Promise<boolean> {
  try {
    await readGuestSession(seat.pass);
    return true;
  } catch (error) {
    if (seatEndReason(error)) return false;
    throw error;
  }
}

/** Asks for a name and uses the invitation only when the person presses Join. */
export function JoinForm({
  inviteToken,
  onJoined,
  onReturn,
}: {
  inviteToken: string;
  onJoined: (seat: PartyGuestSeat) => void;
  /** Back to the place already held in another party. */
  onReturn: (seat: PartyGuestSeat) => void;
}) {
  const t = useT();
  const [stage, setStage] = useState<Stage>({ kind: "loading" });
  const [attempt, setAttempt] = useState(0);
  const [name, setName] = useState(() => {
    const claim = loadClaim();
    return claim?.invite === inviteToken ? claim.name : "";
  });
  const [error, setError] = useState<FormError | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [askReplace, setAskReplace] = useState(false);
  const busy = useRef(false);
  const onJoinedRef = useRef(onJoined);
  useEffect(() => {
    onJoinedRef.current = onJoined;
  }, [onJoined]);

  useEffect(() => {
    let cancelled = false;

    // A used link opened again by the guest who used it leads into their
    // party, when the answer to that claim never arrived. Any other place this
    // browser holds is only offered.
    async function usedInvite(): Promise<Stage | null> {
      const claim = loadClaim();
      if (claim?.invite === inviteToken) {
        if (await holdsLivePlace(claim)) {
          if (!cancelled) onJoinedRef.current(claim);
          return null;
        }
        clearClaim(claim.pass);
      }
      const seat = loadSeat();
      const live = seat !== null && (await holdsLivePlace(seat).catch(() => true));
      return { kind: "invalid", seat: live ? seat : null };
    }

    void lookupInvite(inviteToken)
      .then(
        (invite): Stage => ({ kind: "form", invite }),
        (error: unknown) => {
          if (error instanceof PartyGuestError && error.status === 404) return usedInvite();
          throw error;
        },
      )
      .catch((): Stage => ({ kind: "unreachable" }))
      .then((next) => {
        if (!cancelled && next) setStage(next);
      });
    return () => {
      cancelled = true;
    };
  }, [inviteToken, attempt]);

  async function join(replace: boolean) {
    if (busy.current) return;
    const displayName = cleanName(name);
    if (displayName === "" || [...displayName].length > NAME_MAX) {
      setError("name");
      return;
    }
    busy.current = true;
    setSubmitting(true);
    setError(null);
    const seat = loadSeat();
    try {
      if (seat && !replace && (await holdsLivePlace(seat))) {
        setAskReplace(true);
        return;
      }
      const pending = loadClaim();
      const claim: PartyGuestSeat = {
        pass: pending?.invite === inviteToken ? pending.pass : newGuestPass(),
        name: displayName,
        invite: inviteToken,
      };
      // Kept before it is sent: a claim whose answer is lost has still used
      // the link, and only this pass can get back in.
      saveClaim(claim);
      await claimInvite(inviteToken, claim.pass, displayName);
      onJoined(claim);
    } catch (joinError) {
      const status = joinError instanceof PartyGuestError ? joinError.status : 0;
      if (status === 404) setStage({ kind: "invalid", seat: replace ? seat : null });
      else if (status === 409) setError("full");
      else if (status === 422) setError("name");
      else if (status === 429) setError("busy");
      else setError("failed");
    } finally {
      busy.current = false;
      setSubmitting(false);
    }
  }

  if (stage.kind === "loading") return <RouteLoading />;
  if (stage.kind === "invalid") {
    const { seat } = stage;
    return <InvalidInvite onReturn={seat ? () => onReturn(seat) : undefined} />;
  }
  if (stage.kind === "unreachable") {
    return (
      <GuestCard
        title={t("web.partyGuest.unreachable.title")}
        description={t("web.partyGuest.unreachable.body")}
      >
        <Button
          type="button"
          className="w-full"
          onClick={() => {
            setStage({ kind: "loading" });
            setAttempt((count) => count + 1);
          }}
        >
          {t("common.tryAgain")}
        </Button>
      </GuestCard>
    );
  }

  const host = stage.invite.host_name;
  return (
    <GuestCard
      title={t("web.partyGuest.join.title", { host })}
      description={t("web.partyGuest.join.body", { host })}
    >
      <form
        className="space-y-4"
        noValidate
        onSubmit={(event: FormEvent) => {
          event.preventDefault();
          void join(false);
        }}
      >
        <div className="space-y-2">
          <Label htmlFor="party-guest-name">{t("web.partyGuest.join.name")}</Label>
          <Input
            id="party-guest-name"
            dir="auto"
            autoFocus
            autoComplete="nickname"
            value={name}
            disabled={submitting}
            aria-invalid={error === "name"}
            aria-describedby={error === "name" ? "party-guest-name-error" : "party-guest-name-hint"}
            onChange={(event) => {
              setName(event.target.value);
              setError(null);
            }}
          />
          {error === "name" ? (
            <p id="party-guest-name-error" role="alert" className="text-destructive text-xs">
              {t("web.partyGuest.join.nameInvalid")}
            </p>
          ) : (
            <p id="party-guest-name-hint" className="text-muted-foreground text-xs">
              {t("web.partyGuest.join.nameHint")}
            </p>
          )}
        </div>
        {error && error !== "name" ? (
          <p role="alert" className="text-destructive text-sm">
            {t(JOIN_ERRORS[error])}
          </p>
        ) : null}
        <Button type="submit" className="w-full" disabled={submitting}>
          {t("web.partyGuest.join.submit")}
        </Button>
      </form>
      <ConfirmDialog
        open={askReplace}
        onOpenChange={setAskReplace}
        title={t("web.partyGuest.join.replaceTitle")}
        description={t("web.partyGuest.join.replaceBody")}
        confirmLabel={t("web.partyGuest.join.submit")}
        onConfirm={() => {
          setAskReplace(false);
          void join(true);
        }}
      />
    </GuestCard>
  );
}

export function InvalidInvite({ onReturn }: { onReturn?: () => void }) {
  const t = useT();
  return (
    <GuestCard
      title={t("web.partyGuest.invalid.title")}
      description={t("web.partyGuest.invalid.body")}
    >
      {onReturn ? (
        <Button type="button" className="w-full" onClick={onReturn}>
          {t("web.partyGuest.invalid.return")}
        </Button>
      ) : null}
    </GuestCard>
  );
}
