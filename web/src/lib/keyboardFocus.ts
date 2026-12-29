/**
 * Whether focus is where the viewer took it by keyboard: Tab was pressed since
 * a pointer last was. `:focus-visible` does not say that: Chrome matches it on
 * a button that was clicked as soon as any key is pressed. Focus that a script
 * moves meanwhile stays the keyboard's.
 */
let byKeyboard = false;

if (typeof document !== "undefined") {
  document.addEventListener("keydown", ({ key }) => (byKeyboard ||= key === "Tab"), true);
  document.addEventListener("pointerdown", () => (byKeyboard = false), true);
}

export const focusIsByKeyboard = () => byKeyboard;
