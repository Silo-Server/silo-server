/** The server-wide Silo password switch. On unless it is stored as "false". */
export const LOCAL_LOGIN_KEY = "auth.local_password_login";
export const SIGNUP_KEY = "signup.enabled";

export interface SignupAvailability {
  /** Silo passwords sign in. Invitations and invite codes both create a password account. */
  localLoginOn: boolean;
  /** An invite code can create an account now: the server needs both switches on. */
  signupsOpen: boolean;
}

/**
 * What the saved settings let new people do, by the rule the server applies
 * (auth.Service.IsSignupEnabled). A server without the password switch leaves
 * it out, and passwords are on there. Undefined while the settings are unread.
 */
export function signupAvailability(
  settings: Record<string, string> | undefined,
): SignupAvailability | undefined {
  if (!settings) return undefined;
  const localLoginOn = settings[LOCAL_LOGIN_KEY] !== "false";
  return { localLoginOn, signupsOpen: localLoginOn && settings[SIGNUP_KEY] === "true" };
}
