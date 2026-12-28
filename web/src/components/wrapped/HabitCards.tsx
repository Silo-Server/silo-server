import { useT } from "@/i18n";
import type { Habit } from "./wrappedHabits";
import { Poster } from "./WrappedHighlights";
import "./habitScene.css";

export function HabitCards({ habits }: { habits: Habit[] }) {
  const t = useT();
  return (
    <>
      <h2>{t("web.wrapped.habits.heading")}</h2>
      <ul className="wr-habits">
        {habits.map(({ id, label, line, figure, item }) => (
          <li key={id}>
            {item && <Poster item={item} optional />}
            <div>
              <span>{label}</span>
              {figure && <strong aria-hidden="true">{figure}</strong>}
              <p>{line}</p>
            </div>
          </li>
        ))}
      </ul>
    </>
  );
}
