import { useEffect, useRef, useState, type FormEvent } from "react";
import {
  claimInvite,
  leaveParty,
  lookupInvite,
  PartyGuestError,
  readGuestSession,
  type PartyInvite,
} from "@/api/v2/partyGuest";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { RouteLoading } from "@/components/RouteLoading";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { useT } from "@/i18n";
import {
  clearSeat,
  loadSeat,
  newGuestPass,
  saveSeat,
  type PartyGuestSeat,
} from "@/lib/partyGuestSeat";
import { GuestCard } from "./GuestCard";

const NAME_MAX = 40;

type Stage =
  | { kind: "loading" }
  | { kind: "form"; invite: PartyInvite }
  | { kind: "invalid" }
  | { kind: "unreachable" };

type FormError = "name" | "failed" | "busy";

/** What the server would store of this name: trimmed, without control characters. */
function cleanName(name: string): string {
  return name.replace(/\p{Cc}/gu, "").trim();
}

async function holdsLivePlace(seat: PartyGuestSeat): Promise<boolean> {
  try {
    await readGuestSession(seat.pass);
    return true;
  } catch (error) {
    // Without an answer the place may still be there.
    if (!(error instanceof PartyGuestError)) throw error;
    return false;
  }
}

/** Asks for a name and uses the invitation only when the person presses Join. */
export function JoinForm({
  inviteToken,
  onJoined,
}: {
  inviteToken: string;
  onJoined: (seat: PartyGuestSeat) => void;
}) {
  const t = useT();
  const [stage, setStage] = useState<Stage>({ kind: "loading" });
  const [attempt, setAttempt] = useState(0);
  const [name, setName] = useState(() => {
    const seat = loadSeat();
    return seat?.invite === inviteToken ? seat.name : "";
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
    void (async () => {
      let next: Stage;
      try {
        next = { kind: "form", invite: await lookupInvite(inviteToken) };
      } catch (lookupError) {
        next =
          lookupError instanceof PartyGuestError && lookupError.status === 404
            ? { kind: "invalid" }
            : { kind: "unreachable" };
        // A used link opened again by the guest who used it leads back to
        // their party, also when the answer to that claim never arrived.
        const seat = next.kind === "invalid" ? loadSeat() : null;
        if (seat) {
          try {
            const session = await readGuestSession(seat.pass);
            if (cancelled) return;
            onJoinedRef.current({
              pass: seat.pass,
              guestId: session.guest.id,
              name: session.guest.display_name,
            });
            return;
          } catch (seatError) {
            if (!(seatError instanceof PartyGuestError)) next = { kind: "unreachable" };
          }
        }
      }
      if (!cancelled) setStage(next);
    })();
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
    const stored = loadSeat();
    const pending = stored?.invite === inviteToken ? stored : null;
    const previous = stored && !stored.invite ? stored : null;
    let pass = pending?.pass;
    try {
      if (previous && !replace && (await holdsLivePlace(previous))) {
        setAskReplace(true);
        return;
      }
      pass ??= newGuestPass();
      // Kept before it is sent: a claim whose answer is lost has still used
      // the link, and only this pass can get back in.
      saveSeat({ pass, guestId: "", name: displayName, invite: inviteToken });
      const claimed = await claimInvite(inviteToken, pass, displayName);
      if (previous) void leaveParty(previous.pass).catch(() => undefined);
      onJoined({ pass, guestId: claimed.guest.id, name: claimed.guest.display_name });
    } catch (joinError) {
      if (!(joinError instanceof PartyGuestError)) {
        setError("failed");
        return;
      }
      // A refusal used nothing up, so an earlier place stays this browser's.
      if (joinError.status < 500 && pass) {
        clearSeat(pass);
        if (previous) saveSeat(previous);
      }
      if (joinError.status === 404) setStage({ kind: "invalid" });
      else if (joinError.status === 422) setError("name");
      else if (joinError.status === 429) setError("busy");
      else setError("failed");
    } finally {
      busy.current = false;
      setSubmitting(false);
    }
  }

  if (stage.kind === "loading") return <RouteLoading />;
  if (stage.kind === "invalid") return <InvalidInvite />;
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
        {error === "failed" || error === "busy" ? (
          <p role="alert" className="text-destructive text-sm">
            {t(error === "busy" ? "web.partyGuest.join.busy" : "web.partyGuest.join.failed")}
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

export function InvalidInvite() {
  const t = useT();
  return (
    <GuestCard
      title={t("web.partyGuest.invalid.title")}
      description={t("web.partyGuest.invalid.body")}
    />
  );
}
