/**
 * The Watch Party seat this browser holds as a guest without an account. It
 * outlives a refresh or a closed tab, because an invitation for one person works only once.
 */
export interface PartyGuestSeat {
  /** The guest's only credential, made here. Send it in a header, never in a URL. */
  pass: string;
  name: string;
  /** The invitation this place came from. Another one never opens it. */
  invite: string;
}

const SEAT_KEY = "silo.partyGuest";
/**
 * A place asked for but not confirmed. It is kept apart from the seat, which
 * stays good until the server grants the new place. Trying again uses the same
 * pass: the server may have accepted the first try and lost the answer.
 */
const CLAIM_KEY = "silo.partyGuestClaim";
/**
 * The passes of places given up here that the server has not confirmed. Until
 * it does, such a place counts against the party, and only its pass can end it.
 */
const LEAVING_KEY = "silo.partyGuestLeaving";
const PASS_PATTERN = /^wpg_[A-Za-z0-9_-]{43}$/;

export function newGuestPass(): string {
  const bytes = crypto.getRandomValues(new Uint8Array(32));
  const encoded = btoa(String.fromCharCode(...bytes))
    .replace(/\+/g, "-")
    .replace(/\//g, "_")
    .replace(/=+$/, "");
  return `wpg_${encoded}`;
}

function load(key: string): PartyGuestSeat | null {
  try {
    const seat = JSON.parse(localStorage.getItem(key) ?? "null") as Partial<PartyGuestSeat> | null;
    if (typeof seat?.pass !== "string" || !PASS_PATTERN.test(seat.pass)) return null;
    return {
      pass: seat.pass,
      name: typeof seat.name === "string" ? seat.name : "",
      invite: typeof seat.invite === "string" ? seat.invite : "",
    };
  } catch {
    return null;
  }
}

function save(key: string, seat: PartyGuestSeat): void {
  try {
    localStorage.setItem(key, JSON.stringify(seat));
  } catch {
    // Without storage the seat lasts as long as this page.
  }
}

/** Forgets the place with this pass. One that another tab took since is kept. */
function clear(key: string, pass: string): void {
  if (load(key)?.pass !== pass) return;
  try {
    localStorage.removeItem(key);
  } catch {
    // Storage unavailable
  }
}

export const loadSeat = () => load(SEAT_KEY);
export const clearSeat = (pass: string) => clear(SEAT_KEY, pass);

export const loadClaim = () => load(CLAIM_KEY);
export const saveClaim = (claim: PartyGuestSeat) => save(CLAIM_KEY, claim);
export const clearClaim = (pass: string) => clear(CLAIM_KEY, pass);

/** Makes a granted claim this browser's seat. */
export function confirmClaim(claim: PartyGuestSeat): void {
  save(SEAT_KEY, claim);
  clearClaim(claim.pass);
}

export function loadLeaving(): string[] {
  try {
    const passes = JSON.parse(localStorage.getItem(LEAVING_KEY) ?? "[]") as unknown;
    if (!Array.isArray(passes)) return [];
    return passes.filter((pass) => typeof pass === "string" && PASS_PATTERN.test(pass));
  } catch {
    return [];
  }
}

function saveLeaving(passes: string[]): void {
  try {
    if (passes.length > 0) localStorage.setItem(LEAVING_KEY, JSON.stringify(passes));
    else localStorage.removeItem(LEAVING_KEY);
  } catch {
    // Without storage the place is given up as long as this page is open.
  }
}

export function addLeaving(pass: string): void {
  saveLeaving([...loadLeaving().filter((other) => other !== pass), pass]);
}

export function removeLeaving(pass: string): void {
  saveLeaving(loadLeaving().filter((other) => other !== pass));
}
