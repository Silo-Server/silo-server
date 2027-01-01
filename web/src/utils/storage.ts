const STORAGE_KEYS = {
  ACCESS_TOKEN: "access_token",
  REFRESH_TOKEN: "refresh_token",
  PROFILE_ID: "profile_id",
  PROFILE_TOKEN: "profile_token",
  CURRENT_PROFILE: "current_profile",
  PROFILE_LAUNCH: "silo-profile-launch",
  DEVICE_ID: "silo-device-id",
  VOLUME: "player-volume",
  MUTED: "player-muted",
  BROWSER_DECODING: "silo-player-browser-decoding",
  DISK_BUFFER_BYTES: "silo-player-disk-buffer-bytes",
  STILL_WATCHING_THRESHOLD: "silo-player-still-watching-threshold",
  AUDIOBOOK_SKIP_BACK: "audiobook-skip-back",
  AUDIOBOOK_SKIP_FORWARD: "audiobook-skip-forward",
  AUDIOBOOK_SMART_REWIND: "audiobook-smart-rewind",
  AUDIOBOOK_RATES: "audiobook-rates",
  UI_TEXT_SCALE: "silo-ui-text-scale",
  UI_TEXT_WEIGHT: "silo-ui-text-weight",
  UI_HIGH_CONTRAST: "silo-ui-high-contrast",
  UI_DATE_FORMAT: "silo-ui-date-format",
  UI_TIME_FORMAT: "silo-ui-time-format",
  UI_APP_LANGUAGE: "silo-ui-app-language",
  UI_APP_LANGUAGE_SIGNED_OUT: "silo-ui-app-language-signed-out",
  UI_CACHE_OWNER: "silo-ui-cache-owner",
  CALENDAR_PRESET: "calendar:preset",
  BANDWIDTH_ESTIMATE: "silo-bandwidth-estimate",
  BUFFERING_MODES: "silo-buffering-modes",
  IMAGE_CAPABILITIES: "silo-image-capabilities",
  WEB_PUSH_OWNER: "silo-web-push-owner",
  TV_GUIDE_PREFS: "silo-tv-guide-prefs",
  TV_GUIDE_CHANNEL_WIDTH: "silo-tv-guide-channel-width",
} as const;

export type StorageKey = (typeof STORAGE_KEYS)[keyof typeof STORAGE_KEYS];

function getRaw(key: string): string | null {
  try {
    return localStorage.getItem(key);
  } catch {
    return null;
  }
}

function setRaw(key: string, value: string): void {
  try {
    localStorage.setItem(key, value);
  } catch {
    // Storage full or unavailable
  }
}

function removeRaw(key: string): void {
  try {
    localStorage.removeItem(key);
  } catch {
    // Storage unavailable
  }
}

function getSession(key: string): string | null {
  try {
    return sessionStorage.getItem(key);
  } catch {
    return null;
  }
}

function setSession(key: string, value: string): void {
  try {
    sessionStorage.setItem(key, value);
  } catch {
    // Storage full or unavailable
  }
}

function removeSession(key: string): void {
  try {
    sessionStorage.removeItem(key);
  } catch {
    // Storage unavailable
  }
}

/**
 * The active profile choice: which profile, its PIN proof, and the profile
 * itself. Where it lives depends on the tab's profile scope below.
 */
const PROFILE_SELECTION_KEYS: ReadonlySet<string> = new Set([
  STORAGE_KEYS.PROFILE_ID,
  STORAGE_KEYS.PROFILE_TOKEN,
  STORAGE_KEYS.CURRENT_PROFILE,
]);

/**
 * Whether a new tab opens on the browser's remembered profile, and choosing one
 * here makes it the remembered one ("shared", in localStorage), or the tab only
 * has its own choice ("tab"). A browser set to ask who is watching uses "tab".
 * In both, a tab keeps its own choice in sessionStorage, so picking a profile
 * in one tab leaves the other open tabs alone, also when they reload.
 *
 * Fixed for the life of the tab on first use, from the launch setting at that
 * moment: changing the setting to "ask" takes effect in new tabs, and
 * {@link adoptTabProfileSelection} moves a tab back to the shared choice.
 */
const PROFILE_SCOPE_KEY = "silo-profile-scope";
/** Prefix for a tab's own profile choice, distinct from the legacy sessionStorage proof key. */
const TAB_PROFILE_PREFIX = "silo-tab-profile:";
/**
 * Changes with every sign-in, sign-out, session refused while in use, and start
 * or end of viewing as a user, also when the account stays the same. A tab's own
 * choice from another epoch is void, so no tab loads with a profile chosen
 * before a sign-out. An open tab compares it with the epoch it is on to see
 * what another tab did.
 */
const PROFILE_EPOCH_KEY = "silo-profile-epoch";
const TAB_PROFILE_EPOCH_KEY = `${TAB_PROFILE_PREFIX}epoch`;

type ProfileScope = "shared" | "tab";

function profileScope(): ProfileScope {
  const stored = getSession(PROFILE_SCOPE_KEY);
  if (stored === "shared" || stored === "tab") return stored;
  const scope: ProfileScope = getRaw(STORAGE_KEYS.PROFILE_LAUNCH) === "ask" ? "tab" : "shared";
  setSession(PROFILE_SCOPE_KEY, scope);
  rereadProfileChoice();
  return scope;
}

function currentProfileEpoch(): string {
  return getRaw(PROFILE_EPOCH_KEY) ?? "";
}

type ProfileValues = Map<string, string | null>;
type ProfileChoice = { epoch: string; values: ProfileValues };

function setTabProfileValue(key: string, value: string | null): void {
  if (value === null) removeSession(`${TAB_PROFILE_PREFIX}${key}`);
  else setSession(`${TAB_PROFILE_PREFIX}${key}`, value);
}

/**
 * The profile choice this tab is using, as this page load first read it and
 * then whatever this tab chose. sessionStorage has the same choice for a
 * reload; the memory copy is what a tab goes on with after another tab started
 * a new epoch, which voids the stored one.
 */
let profileChoice: ProfileChoice | null = null;

/** Makes this tab take the stored profile choice again, as a page load does. */
export function rereadProfileChoice(): void {
  profileChoice = null;
}

/**
 * The choice a page load starts with: this tab's own, or else the remembered
 * one. A tab that was open before does not take a remembered profile together
 * with its PIN proof: the PIN was entered in another tab, maybe by someone else.
 *
 * Its own PIN proof counts only while that profile is still the remembered one.
 * The browser can bring a closed tab back with its sessionStorage, and picking
 * another profile since then has locked this one again. The remembered proof is
 * then the newer one: the PIN may have changed. A browser that asks who is
 * watching remembers no profile to compare with.
 */
function readProfileValues(scope: ProfileScope, epoch: string): ProfileValues {
  const read = (from: (key: string) => string | null): ProfileValues =>
    new Map([...PROFILE_SELECTION_KEYS].map((key) => [key, from(key)]));
  const tabEpoch = getSession(TAB_PROFILE_EPOCH_KEY);
  if (tabEpoch === epoch) {
    const own = read((key) => getSession(`${TAB_PROFILE_PREFIX}${key}`));
    const proof = own.get(STORAGE_KEYS.PROFILE_TOKEN) ?? null;
    if (scope === "tab" || proof === null) return own;
    if (own.get(STORAGE_KEYS.PROFILE_ID) !== getRaw(STORAGE_KEYS.PROFILE_ID)) {
      return read(() => null);
    }
    return own.set(STORAGE_KEYS.PROFILE_TOKEN, getRaw(STORAGE_KEYS.PROFILE_TOKEN) ?? proof);
  }
  const provenElsewhere = tabEpoch !== null && getRaw(STORAGE_KEYS.PROFILE_TOKEN) !== null;
  if (scope === "tab" || provenElsewhere) return read(() => null);
  return read(getRaw);
}

function applyProfileChoice(epoch: string, values: ProfileValues): ProfileChoice {
  for (const [key, value] of values) setTabProfileValue(key, value);
  setSession(TAB_PROFILE_EPOCH_KEY, epoch);
  return (profileChoice = { epoch, values });
}

function currentProfileChoice(): ProfileChoice {
  // First, because a scope that is new to the tab drops the choice in memory.
  const scope = profileScope();
  if (profileChoice) return profileChoice;
  const epoch = currentProfileEpoch();
  return applyProfileChoice(epoch, readProfileValues(scope, epoch));
}

/**
 * The epoch another tab started since this tab read its profile choice, or
 * null while this tab is on the stored one.
 */
export function changedProfileEpoch(): string | null {
  const { epoch } = currentProfileChoice();
  const stored = currentProfileEpoch();
  return epoch === stored ? null : stored;
}

/**
 * Keeps this tab's profile choice in the epoch another tab started. Only for a
 * tab whose own sign-in is the stored one in that epoch, as after another tab
 * ends viewing as a user: its choice is then the browser's to remember again.
 */
export function keepProfileChoiceIn(epoch: string): void {
  applyProfileChoice(epoch, currentProfileChoice().values);
}

/**
 * Changes this tab's choice and, while the tab is on the stored epoch, the
 * stored one. Once another tab started a new epoch, the stored choice belongs
 * to that tab's session and this tab changes only its own.
 *
 * In a "shared" tab, choosing a profile makes it the remembered one. The other
 * values, and clearing the profile, reach the remembered choice only while that
 * is still this tab's profile, so a PIN proof never lands beside a profile
 * picked in another tab and a refused one never forgets that profile.
 */
function writeProfileValue(key: string, value: string | null): void {
  const { values } = currentProfileChoice();
  const previousId = values.get(STORAGE_KEYS.PROFILE_ID) ?? null;
  values.set(key, value);
  if (changedProfileEpoch() !== null) return;

  setTabProfileValue(key, value);
  if (profileScope() === "tab") return;
  const choosing = key === STORAGE_KEYS.PROFILE_ID && value !== null;
  if (!choosing && getRaw(STORAGE_KEYS.PROFILE_ID) !== previousId) return;
  if (value === null) removeRaw(key);
  else setRaw(key, value);
}

function get(key: StorageKey): string | null {
  if (!PROFILE_SELECTION_KEYS.has(key)) return getRaw(key);
  return currentProfileChoice().values.get(key) ?? null;
}

function set(key: StorageKey, value: string): void {
  if (PROFILE_SELECTION_KEYS.has(key)) writeProfileValue(key, value);
  else setRaw(key, value);
}

function remove(key: StorageKey): void {
  if (PROFILE_SELECTION_KEYS.has(key)) writeProfileValue(key, null);
  else removeRaw(key);
}

export const storage = { KEYS: STORAGE_KEYS, get, set, remove };

/** True when this tab keeps its own profile choice rather than the browser's. */
export function hasTabProfileScope(): boolean {
  return profileScope() === "tab";
}

/**
 * Makes this tab's profile choice, when it has one, the remembered profile, for
 * a switch back to remembering it.
 */
export function adoptTabProfileSelection(): void {
  if (profileScope() !== "tab") return;
  const { values } = currentProfileChoice();
  setSession(PROFILE_SCOPE_KEY, "shared");
  // After another tab started a new epoch, the remembered profile is that tab's.
  if (changedProfileEpoch() !== null) return;
  if ((values.get(STORAGE_KEYS.PROFILE_ID) ?? null) !== null) {
    for (const [key, value] of values) {
      if (value === null) removeRaw(key);
      else setRaw(key, value);
    }
  }
}

/**
 * This tab signed in or out, or started or ended viewing as a user: drop the
 * remembered profile and void the stored choice of every tab.
 *
 * Call it after storing the new session (or its absence). The epoch is written
 * last, so a tab that sees it change finds everything before it in place.
 */
export function endProfileEpoch(): void {
  for (const key of PROFILE_SELECTION_KEYS) {
    removeRaw(key);
    setTabProfileValue(key, null);
  }
  setRaw(PROFILE_EPOCH_KEY, `${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`);
  rereadProfileChoice();
}

const HOME_BANNER_PREFIX = "silo-home-banner:";

/**
 * Whether a profile's Home showed a banner the last time it loaded in this
 * browser, so Home's first loading screen can reserve one only for profiles
 * that have it. A profile with no record gets no banner, as the default Home
 * layout has none.
 */
export const homeBannerHint = {
  get(profileId: string | null): boolean {
    return profileId !== null && getRaw(`${HOME_BANNER_PREFIX}${profileId}`) === "1";
  },
  set(profileId: string | null, shown: boolean): void {
    if (profileId === null) return;
    if (shown) setRaw(`${HOME_BANNER_PREFIX}${profileId}`, "1");
    else removeRaw(`${HOME_BANNER_PREFIX}${profileId}`);
  },
};

const HOME_ON_NOW_PREFIX = "silo-home-on-now:";

/** Where an On Now row stands on Home: after a section, or at the top. */
export interface OnNowPlace {
  id: string;
  after: string | null;
}

/**
 * Where On Now rows with cards stood on a profile's Home the last time it
 * loaded in this browser, so Home can hold their places until it knows them
 * again. A profile with no record gets none.
 */
export const homeOnNowHint = {
  get(profileId: string | null): readonly OnNowPlace[] {
    if (profileId === null) return [];
    try {
      const places: unknown = JSON.parse(getRaw(`${HOME_ON_NOW_PREFIX}${profileId}`) ?? "[]");
      if (!Array.isArray(places)) return [];
      return places.filter(
        (place): place is OnNowPlace =>
          typeof place?.id === "string" &&
          (place.after === null || typeof place.after === "string"),
      );
    } catch {
      return [];
    }
  },
  set(profileId: string | null, places: readonly OnNowPlace[]): void {
    if (profileId === null) return;
    const key = `${HOME_ON_NOW_PREFIX}${profileId}`;
    if (places.length === 0) removeRaw(key);
    else setRaw(key, JSON.stringify(places.map(({ id, after }) => ({ id, after }))));
  },
  /** Forgets the rows Home no longer has, and takes the others' places from `rows`. */
  keepOnly(profileId: string | null, rows: readonly OnNowPlace[]): void {
    const held = new Set(this.get(profileId).map(({ id }) => id));
    this.set(
      profileId,
      rows.filter(({ id }) => held.has(id)),
    );
  },
  /** Holds a row's place from now on, or no longer: a row with no cards is not drawn. */
  note(profileId: string | null, place: OnNowPlace, hasCards: boolean): void {
    const others = this.get(profileId).filter(({ id }) => id !== place.id);
    this.set(profileId, hasCards ? [...others, place] : others);
  },
};

const REQUESTS_ENTRY_PREFIX = "silo-requests-entry:";

/**
 * Whether the sidebar last listed Requests for a person (see `personId`) in
 * this browser, so it can keep the entry's place while the server is asked
 * again. It says where to draw the entry and never grants access. A person
 * with no record gets no entry until the server answers.
 */
export const requestsEntryHint = {
  get(person: string | null): boolean {
    return person !== null && getRaw(`${REQUESTS_ENTRY_PREFIX}${person}`) === "1";
  },
  set(person: string | null, shown: boolean): void {
    if (person === null) return;
    if (shown) setRaw(`${REQUESTS_ENTRY_PREFIX}${person}`, "1");
    else removeRaw(`${REQUESTS_ENTRY_PREFIX}${person}`);
  },
};

/**
 * Namespace used before anyone has ever signed in on this browser. Values
 * written here are the device's own defaults, not any account's.
 */
const DEVICE_NAMESPACE = "device";

/**
 * Which namespace a read or write belongs to.
 *
 * A known account always uses its own. A `null` owner means auth is still
 * bootstrapping or nobody is signed in, and we fall back to the last account
 * that wrote here so the login screen and the pre-auth first paint keep the
 * look this device last used. That fallback cannot leak into a signed-in
 * session: the moment auth resolves, the owner is exact.
 */
function namespaceFor(owner: string | null): string {
  if (owner !== null) return owner;
  return getRaw(STORAGE_KEYS.UI_CACHE_OWNER) ?? DEVICE_NAMESPACE;
}

/**
 * Device-local mirrors of server-side, per-account settings, so the UI can
 * paint before the settings request resolves. Covers text scale, text weight,
 * high contrast, date/time format, and app language.
 *
 * Values are namespaced by the identity that owns them — user id plus active
 * profile id (`silo-ui-text-scale:7:p1`) — so a second account or a sibling profile
 * signing in on a shared browser simply finds nothing where the first one's
 * values would have been. A miss is just a miss: every caller
 * already parses a missing value into the correct default, and the settings
 * response repopulates the namespace when it lands.
 *
 * Namespacing rather than tagging-and-clearing matters for three reasons.
 * Nothing is ever deleted, so returning to the first account still paints their
 * look with no cold start. There is no shared stamp for a second tab, a stale
 * debounce timer, or an out-of-order effect to race on. And widening ownership
 * — appearance moved from user scope to profile scope with the settings
 * contract, and the owner token widened with it — is a change to
 * `appearanceCacheOwner` alone, which no caller can forget to apply.
 *
 * Values written before namespacing existed sit at the bare key and are simply
 * ignored. Those users take one cold paint, after which the mirror below has
 * repopulated their namespace from the server, which holds all of these
 * settings anyway.
 */
export const appearanceCache = {
  /** The cached value for `owner`, or null when they have none. */
  get(key: StorageKey, owner: string | null): string | null {
    return getRaw(`${key}:${namespaceFor(owner)}`);
  },
  /** Write a value into `owner`'s namespace. */
  set(key: StorageKey, value: string, owner: string | null): void {
    setRaw(`${key}:${namespaceFor(owner)}`, value);
    if (owner !== null) setRaw(STORAGE_KEYS.UI_CACHE_OWNER, owner);
  },
  /**
   * Drop `owner`'s cached value, so the next cold start falls back rather than
   * painting a preference the server no longer holds. Needed because the
   * server's answer is authoritative once loaded: when another client deletes
   * an appearance setting, the effective response simply omits it, and a cache
   * that only ever grows would keep the removed value alive on this browser
   * forever. Deliberately scoped to one owner — clearing another identity's
   * namespace is what the ownership tests exist to prevent.
   */
  remove(key: StorageKey, owner: string | null): void {
    removeRaw(`${key}:${namespaceFor(owner)}`);
  },
};
