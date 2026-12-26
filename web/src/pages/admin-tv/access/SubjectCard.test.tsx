// @vitest-environment jsdom
import { fireEvent, render, screen } from "@testing-library/react";
import { useState } from "react";
import { expect, it, vi } from "vitest";

import { SubjectCard } from "./SubjectCard";

vi.mock("./TvAllowancesCard", () => ({
  TvAllowancesCard: function Card() {
    const [draft, setDraft] = useState("");
    return (
      <input aria-label="Draft" value={draft} onChange={(event) => setDraft(event.target.value)} />
    );
  },
}));

it("keeps an unsaved access change when live streams become not allowed", () => {
  const subject = { kind: "group", groupId: "3" } as unknown as Parameters<
    typeof SubjectCard
  >[0]["subject"];
  const { rerender } = render(<SubjectCard subject={subject} />);
  fireEvent.change(screen.getByLabelText("Draft"), { target: { value: "Antenna" } });
  rerender(<SubjectCard subject={subject} noLiveStreams />);
  expect(screen.getByRole("note")).toBeVisible();
  expect(screen.getByLabelText("Draft")).toHaveValue("Antenna");
});
