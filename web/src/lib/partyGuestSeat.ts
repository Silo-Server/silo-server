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
 * Starts the key of a place given up here that the server has not confirmed.
 * Until it does, the place counts against the party, and only its pass can end
 * it. Each has a key of its own, so that tabs never overwrite one another's.
 */
const LEAVING_KEY = "silo.partyGuestLeaving.";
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
    return Object.keys(localStorage)
      .filter((key) => key.startsWith(LEAVING_KEY))
      .map((key) => key.slice(LEAVING_KEY.length))
      .filter((pass) => PASS_PATTERN.test(pass));
  } catch {
    return [];
  }
}

export function addLeaving(pass: string): void {
  try {
    localStorage.setItem(LEAVING_KEY + pass, "1");
  } catch {
    // Without storage the place is given up as long as this page is open.
  }
}

export function removeLeaving(pass: string): void {
  try {
    localStorage.removeItem(LEAVING_KEY + pass);
  } catch {
    // Storage unavailable
  }
}
