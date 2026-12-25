// @vitest-environment jsdom
import { fireEvent, render, screen } from "@testing-library/react";
import { useState } from "react";
import { expect, it } from "vitest";

import { LiveStreamCountInput } from "./LiveStreamCountInput";

function Form() {
  const [value, setValue] = useState(2);
  return (
    <>
      <LiveStreamCountInput id="live" label="Streams" value={value} onChange={setValue} />
      <output>{value}</output>
      <button onClick={() => setValue(2)}>Discard</button>
    </>
  );
}

it("shows the stored number again after Discard, and keeps the last one while the box is empty", () => {
  render(<Form />);
  const box = screen.getByRole("spinbutton", { name: "Streams" });
  fireEvent.change(box, { target: { value: "5" } });
  expect(screen.getByRole("status")).toHaveTextContent("5");
  fireEvent.click(screen.getByRole("button", { name: "Discard" }));
  expect(box).toHaveValue(2);
  fireEvent.change(box, { target: { value: "" } });
  expect(box).toHaveValue(null);
  expect(screen.getByRole("status")).toHaveTextContent("2");
  fireEvent.blur(box);
  expect(box).toHaveValue(2);
});

it("stops at the highest number the server stores", () => {
  render(<Form />);
  const box = screen.getByRole("spinbutton", { name: "Streams" });
  fireEvent.change(box, { target: { value: "99999999999" } });
  expect(screen.getByRole("status")).toHaveTextContent("2147483647");
  expect(box).toHaveValue(2147483647);
});
