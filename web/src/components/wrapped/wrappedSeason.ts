// The 15 local dates on either side of New Year's Day belong to one recap.
export function wrappedSeason(now = new Date()): number | null {
  if (now.getMonth() === 11 && now.getDate() >= 17) return now.getFullYear();
  if (now.getMonth() === 0 && now.getDate() <= 16) return now.getFullYear() - 1;
  return null;
}
