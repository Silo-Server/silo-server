import { expect, it, vi } from "vitest";
import { loadCardMark } from "./wrappedCard";

it("lets the ticket export without a logo when decoding stalls", async () => {
  vi.useFakeTimers();
  const image = document.createElement("img");
  image.decode = () => new Promise(() => {});
  vi.stubGlobal("Image", function () {
    return image;
  });
  try {
    const mark = loadCardMark();
    await vi.advanceTimersByTimeAsync(2000);
    expect(await Promise.race([mark, "still waiting"])).toBeNull();
  } finally {
    vi.unstubAllGlobals();
    vi.useRealTimers();
  }
});
