import { numberText, type Translate } from "@/i18n";
import { formatTime } from "@/player/utils/formatTime";

/** "−1:32": how far behind live, as the bar and its bubble show it. */
export function behindClock(seconds: number): string {
  return `−${formatTime(Math.max(0, Math.round(seconds)))}`;
}

/** "2 minutes behind live", for a screen reader. */
export function behindText(t: Translate, seconds: number): string {
  const whole = Math.max(1, Math.round(seconds));
  if (whole < 60) return t("web.tv.live.behind", { count: whole, count_text: numberText(whole) });
  const minutes = Math.round(whole / 60);
  return t("web.tv.live.behindMinutes", { count: minutes, count_text: numberText(minutes) });
}
