import { afterEach, describe, expect, it, vi } from "vitest";
import {
  OPTIONAL_SLICE_WAIT_MS,
  fallbackFontForSubtitle,
  fallbackFontUrlsForSubtitle,
  loadSubtitleFallbackFontData,
} from "./subtitleFonts";

/** An ASS script with one Dialogue line per entry, under the given style font. */
function ass(lines: string[], { font = "Microsoft YaHei", header = "" } = {}): string {
  return [
    "[Script Info]",
    "ScriptType: v4.00+",
    header,
    "",
    "[V4+ Styles]",
    "Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding",
    `Style: Default,${font},48,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,2,0,2,10,10,10,1`,
    "",
    "[Events]",
    "Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text",
    ...lines.map((text) => `Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,${text}`),
  ].join("\n");
}

// Each case names the font family JASSUB must use as its default so the
// track's glyphs render instead of tofu, or null to keep the Latin default.
describe("fallbackFontForSubtitle", () => {
  it.each([
    // Language tags, as the server reports them for sidecars and embedded tracks.
    ["zh", ["你好，世界"], "noto sans sc thin"],
    ["chi", ["你好"], "noto sans sc thin"],
    ["zh-Hans", ["你好"], "noto sans sc thin"],
    ["zh-Hant", ["你好"], "noto sans tc thin"],
    ["zh-TW", ["你好"], "noto sans tc thin"],
    ["zh_hk", ["你好"], "noto sans tc thin"],
    ["zh-Hans-HK", ["你好"], "noto sans sc thin"],
    ["zh-Hant-CN", ["你好"], "noto sans tc thin"],
    ["ja", ["こんにちは"], "noto sans jp thin"],
    ["jpn", ["日本"], "noto sans jp thin"],
    ["ko", ["안녕하세요"], "noto sans kr thin"],
    ["kor", ["안녕"], "noto sans kr thin"],
    ["ar", ["hello"], "noto sans arabic"],
    ["th", ["hello"], "noto sans thai"],
    // A generic Chinese tag on a Traditional script picks the Traditional font.
    ["zh", ["這個時候我們說話"], "noto sans tc thin"],
    ["chi", ["这个时候我们說话"], "noto sans sc thin"],
    // No usable tag: the script in the text decides.
    [undefined, ["你好，世界！这是简体中文字幕测试。"], "noto sans sc thin"],
    ["und", ["這個時候我們說話"], "noto sans tc thin"],
    ["", ["今日はいい天気ですね"], "noto sans jp thin"],
    ["", ["오늘 날씨가 좋네요"], "noto sans kr thin"],
    ["", ["مرحبا"], "noto sans arabic"],
    ["", ["สวัสดี"], "noto sans thai"],
    // The katakana middle dot also separates names in Chinese text.
    [undefined, ["张伟・刘德华，你说什么？"], "noto sans sc thin"],
    // Chinese text with a little kana stays Chinese; Japanese text with
    // Chinese-looking kanji stays Japanese.
    [undefined, ["我们の朋友说这个时候来"], "noto sans sc thin"],
    [undefined, ["時間が来ると会いに行きますよ"], "noto sans jp thin"],
    [undefined, ["東京駅東口で集合", "開演時間は午後七時"], "noto sans jp thin"],
    [undefined, ["お前は何をしているんだ？\\N你在干什么？"], "noto sans sc thin"],
    // A Chinese track with a Korean song line keeps the Chinese font.
    [undefined, ["这个时候我们说话", "我们走吧，你说呢", "♪ 사랑해"], "noto sans sc thin"],
    // Korean text uses the katakana middle dot too.
    [undefined, ["안녕・・・"], "noto sans kr thin"],
    // Latin needs no fallback.
    [undefined, ["Hello, world"], null],
  ])("language %j with %j uses %j", (language, lines, family) => {
    expect(fallbackFontForSubtitle(language, ass(lines))?.family ?? null).toBe(family);
  });
});

describe("loadSubtitleFallbackFontData", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  async function sliceOf(language: string, content: string) {
    const font = fallbackFontForSubtitle(language, content)!;
    const [slice] = (await fallbackFontUrlsForSubtitle(font, content)).slice(font.urls.length);
    return { font, slice };
  }

  it("stops waiting for a slice that never answers", async () => {
    const content = ass(["♪ 你好"]);
    const { font, slice } = await sliceOf("zh-Hant", content);
    vi.useFakeTimers();
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) =>
        url === slice
          ? new Promise<Response>(() => {})
          : Promise.resolve(new Response(new Uint8Array([4, 5, 6]))),
      ),
    );

    const data = loadSubtitleFallbackFontData(font, content);
    await vi.advanceTimersByTimeAsync(OPTIONAL_SLICE_WAIT_MS);
    await expect(data).resolves.toEqual([new Uint8Array([4, 5, 6])]);

    // The next load asks for the slice again instead of waiting on the stalled request.
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => new Response(new Uint8Array(url === slice ? [7] : [4, 5, 6]))),
    );
    await expect(loadSubtitleFallbackFontData(font, content)).resolves.toEqual([
      new Uint8Array([4, 5, 6]),
      new Uint8Array([7]),
    ]);
  });
});
