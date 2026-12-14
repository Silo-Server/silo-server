import { v2, V2TransportError } from "./request";

/** Redeem once and keep only the password token, even if an older server also returns a code. */
export async function redeemSignInLink(token: string): Promise<string> {
  const result = await v2("POST /api/v2/auth/sign-in-links/redeem", {
    body: { token },
    retryAuthentication: false,
  });
  if (typeof result?.set_password_token !== "string" || !result.set_password_token) {
    throw new V2TransportError("redeemSignInLink", 200, "Invalid sign-in link response");
  }
  return result.set_password_token;
}

/** Sets the account's password with a redeemed sign-in link's token. */
export async function setSignInLinkPassword(token: string, newPassword: string): Promise<void> {
  await v2("POST /api/v2/auth/sign-in-links/set-password", {
    body: { token, new_password: newPassword },
    retryAuthentication: false,
  });
}
