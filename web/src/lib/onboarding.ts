const HOUSEHOLD_DONE_KEY = "onboarding_household_done";

/**
 * Marks the household-setup step as passed for this browser so a reload
 * mid-onboarding doesn't loop back into it. Account-scoped by design: the
 * screen itself is a one-time entrance, not per-profile state.
 */
export function setHouseholdSetupDone(): void {
  try {
    localStorage.setItem(HOUSEHOLD_DONE_KEY, "true");
  } catch {
    // Ignore.
  }
}

export function isHouseholdSetupDone(): boolean {
  try {
    return localStorage.getItem(HOUSEHOLD_DONE_KEY) === "true";
  } catch {
    return true;
  }
}

export function clearHouseholdSetupDone(): void {
  try {
    localStorage.removeItem(HOUSEHOLD_DONE_KEY);
  } catch {
    // Ignore.
  }
}
