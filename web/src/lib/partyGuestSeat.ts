/**
 * The Watch Party seat this browser holds as a guest without an account. It
 * outlives a refresh or a closed tab, because an invitation works only once.
 */
export interface PartyGuestSeat {
  /** The guest's only credential, made here. Send it in a header, never in a URL. */
  pass: string;
  /** Empty until the server confirmed the claim. */
  guestId: string;
  name: string;
  /**
   * The invitation a claim still waits on, so trying it again uses the same
   * pass: the server may have accepted the first try and lost the answer.
   */
  invite?: string;
}

const KEY = "silo.partyGuest";

export function newGuestPass(): string {
  const bytes = crypto.getRandomValues(new Uint8Array(32));
  const encoded = btoa(String.fromCharCode(...bytes))
    .replace(/\+/g, "-")
    .replace(/\//g, "_")
    .replace(/=+$/, "");
  return `wpg_${encoded}`;
}

export function loadSeat(): PartyGuestSeat | null {
  try {
    const seat = JSON.parse(localStorage.getItem(KEY) ?? "null") as Partial<PartyGuestSeat> | null;
    if (typeof seat?.pass !== "string" || !/^wpg_[A-Za-z0-9_-]{43}$/.test(seat.pass)) return null;
    return {
      pass: seat.pass,
      guestId: typeof seat.guestId === "string" ? seat.guestId : "",
      name: typeof seat.name === "string" ? seat.name : "",
      ...(typeof seat.invite === "string" ? { invite: seat.invite } : {}),
    };
  } catch {
    return null;
  }
}

export function saveSeat(seat: PartyGuestSeat): void {
  try {
    localStorage.setItem(KEY, JSON.stringify(seat));
  } catch {
    // Without storage the seat lasts as long as this page.
  }
}

/** Forgets the seat with this pass. One that another tab took since is kept. */
export function clearSeat(pass: string): void {
  if (loadSeat()?.pass !== pass) return;
  try {
    localStorage.removeItem(KEY);
  } catch {
    // Storage unavailable
  }
}
