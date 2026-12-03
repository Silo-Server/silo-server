import { afterEach, describe, expect, it, vi } from "vitest";
import {
  fallbackFontForSubtitle,
  fallbackFontUrlsForSubtitle,
  loadSubtitleFallbackFontData,
} from "./subtitleFonts";

// Each case names the font family JASSUB must use as its default so the
// track's glyphs render instead of tofu, or null to keep the Latin default.
describe("fallbackFontForSubtitle", () => {
  it.each([
    // Language tags, as the server reports them for sidecars and embedded tracks.
    ["zh", "Dialogue: 你好，世界", "noto sans sc thin"],
    ["chi", "Dialogue: 你好", "noto sans sc thin"],
    ["zh-Hans", "Dialogue: 你好", "noto sans sc thin"],
    ["zh-Hant", "Dialogue: 你好", "noto sans tc thin"],
    ["zh-TW", "Dialogue: 你好", "noto sans tc thin"],
    ["zh_hk", "Dialogue: 你好", "noto sans tc thin"],
    ["zh-Hans-HK", "Dialogue: 你好", "noto sans sc thin"],
    ["zh-Hant-CN", "Dialogue: 你好", "noto sans tc thin"],
    ["ja", "Dialogue: こんにちは", "noto sans jp thin"],
    ["jpn", "Dialogue: 日本", "noto sans jp thin"],
    ["ko", "Dialogue: 안녕하세요", "noto sans kr thin"],
    ["kor", "Dialogue: 안녕", "noto sans kr thin"],
    ["ar", "Dialogue: hello", "noto sans arabic"],
    ["th", "Dialogue: hello", "noto sans thai"],
    // A generic Chinese tag on a Traditional script picks the Traditional font.
    ["zh", "Dialogue: 這個時候我們說話", "noto sans tc thin"],
    ["chi", "Dialogue: 这个时候我们說话", "noto sans sc thin"],
    // No usable tag: the script in the text decides.
    [undefined, "Dialogue: 你好，世界！这是简体中文字幕测试。", "noto sans sc thin"],
    ["und", "Dialogue: 這個時候我們說話", "noto sans tc thin"],
    ["", "Dialogue: 今日はいい天気ですね", "noto sans jp thin"],
    ["", "Dialogue: 오늘 날씨가 좋네요", "noto sans kr thin"],
    ["", "Dialogue: مرحبا", "noto sans arabic"],
    ["", "Dialogue: สวัสดี", "noto sans thai"],
    // The katakana middle dot also separates names in Chinese text.
    [undefined, "Dialogue: 张伟・刘德华，你说什么？", "noto sans sc thin"],
    // Chinese text with a little kana stays Chinese; Japanese text with
    // Chinese-looking kanji stays Japanese.
    [undefined, "Dialogue: 我们の朋友说这个时候来", "noto sans sc thin"],
    [undefined, "Dialogue: 時間が来ると会いに行きますよ", "noto sans jp thin"],
    [undefined, "Dialogue: 東京駅東口で集合\\NDialogue: 開演時間は午後七時", "noto sans jp thin"],
    [undefined, "Dialogue: お前は何をしているんだ？\\N你在干什么？", "noto sans sc thin"],
    // Latin needs no fallback.
    [undefined, "Dialogue: Hello, world", null],
  ])("language %j with %j uses %j", (language, content, family) => {
    expect(fallbackFontForSubtitle(language, content)?.family ?? null).toBe(family);
  });
});

// Characters outside a regional subset come from a Fontsource slice of the
// same family. Slice numbers are Fontsource's packaging, so only the family
// of the added file is asserted; a browser run checks the glyphs.
describe("fallbackFontUrlsForSubtitle", () => {
  it.each([
    ["zh", "Dialogue: ♪你好♪", "sc"],
    ["zh-Hant", "Dialogue: 你好！", "tc"],
    ["ja", "Dialogue: えーと～", "jp"],
    ["ko", "Dialogue: ♪ 봄날", "kr"],
    // A Russian track with Japanese lyrics keeps its Cyrillic.
    ["ru", "Dialogue: Привет\nDialogue: こんにちは", "jp"],
  ])("language %j with %j adds one %s slice", async (language, content, family) => {
    const font = fallbackFontForSubtitle(language, content)!;
    const urls = await fallbackFontUrlsForSubtitle(font, content);
    expect(urls.slice(0, font.urls.length)).toEqual(font.urls);
    expect(urls.slice(font.urls.length)).toEqual([
      expect.stringMatching(new RegExp(`/noto-sans-${family}-[^/]+-400-normal[^/]*\\.woff2$`)),
    ]);
  });

  it("loads only the regional subset for text it covers", async () => {
    const font = fallbackFontForSubtitle("zh", "Dialogue: 你好世界 Hello")!;
    await expect(fallbackFontUrlsForSubtitle(font, "Dialogue: 你好世界 Hello")).resolves.toEqual(
      font.urls,
    );
  });
});

describe("loadSubtitleFallbackFontData", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("keeps the regional subset when a slice fails to load", async () => {
    const content = "Dialogue: ♪ 안녕";
    const font = fallbackFontForSubtitle("ko", content)!;
    const [slice] = (await fallbackFontUrlsForSubtitle(font, content)).slice(font.urls.length);
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) =>
        url === slice
          ? new Response(null, { status: 503 })
          : new Response(new Uint8Array([1, 2, 3])),
      ),
    );

    await expect(loadSubtitleFallbackFontData(font, content)).resolves.toEqual([
      new Uint8Array([1, 2, 3]),
    ]);
  });
});
