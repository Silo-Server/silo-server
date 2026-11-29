/** An account's page in Users, on the tab where a provider account is linked. */
export function adminUserSignInPath(id: string | number) {
  return `/admin/users/${id}?tab=sign-in`;
}
