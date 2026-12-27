import type { V2Result } from "@/api/v2/request";
import { useT } from "@/i18n";
import { watchingMoon, type WatchingSign } from "./wrappedSign";
import "./watchingSignScene.css";

// Lines between stars on a 100 by 100 sky, drawn after each sign's name.
const constellations: Record<WatchingSign, string[]> = {
  // Five-pointed star
  rewatcher: ["50,8 61,38 93,39 67,58 77,90 50,71 23,90 33,58 7,39 39,38 50,8"],
  // Lantern with a handle
  oldSoul: [
    "36,24 50,6 64,24",
    "36,24 64,24 76,44 70,84 30,84 24,44 36,24",
    "50,42 57,58 50,70 43,58 50,42",
  ],
  // Curtains drawn to either side
  cinephile: ["6,12 50,18 94,12", "6,12 10,88 24,84 26,58 50,18", "94,12 90,88 76,84 74,58 50,18"],
  // Anchor
  loyalist: ["50,24 41,15 50,6 59,15 50,24 50,92", "32,38 68,38", "12,62 24,82 50,92 76,82 88,62"],
  // Comet with three trails
  binger: ["78,14 92,24 86,40 70,40 64,24 78,14", "64,24 8,58", "66,34 18,78", "70,40 40,92"],
  // Two waves
  ritual: ["4,50 18,28 34,34 40,52 54,30 70,34 78,52 94,34", "4,76 22,58 40,76 58,58 76,76 94,58"],
  // Folded map with a route
  explorer: [
    "6,22 34,12 66,24 94,14 94,78 66,88 34,76 6,86 6,22",
    "34,12 34,76",
    "66,24 66,88",
    "18,64 46,42 80,48",
  ],
};

export function WatchingSignScene({
  sign,
  report,
}: {
  sign: WatchingSign;
  report: V2Result<"GET /api/v2/history/wrapped">;
}) {
  const t = useT();
  const lines = constellations[sign];
  const stars = [...new Set(lines.join(" ").split(" "))].map((star) => star.split(","));
  return (
    <>
      <svg className="wr-constellation" viewBox="0 0 100 100" aria-hidden="true">
        {lines.map((points) => (
          <polyline key={points} points={points} />
        ))}
        {stars.map(([x, y], i) => (
          <circle key={i} cx={x} cy={y} r={i % 3 ? 1.3 : 2.1} />
        ))}
      </svg>
      <h2>{t("web.wrapped.signs.heading")}</h2>
      <strong className="wr-stat">{t(`web.wrapped.signs.${sign}.name`)}</strong>
      <p>{t(`web.wrapped.signs.${sign}.reading`)}</p>
      {report.usual_hour !== undefined && (
        <p className="wr-moon">{t(`web.wrapped.signs.moon.${watchingMoon(report.usual_hour)}`)}</p>
      )}
      <small>{t("web.wrapped.signs.footnote")}</small>
    </>
  );
}
