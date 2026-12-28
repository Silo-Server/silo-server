import { describe, expect, it } from "vitest";

import { channelMonogram } from "./channelName";

describe("a channel's initials, for the tile that stands in for its logo", () => {
  it.each([
    ["Series Marathon", "SM"],
    ["News", "NE"],
    ["ABC News HD", "AN"],
    ["5 USA", "5U"],
    // A prefix every channel of a source shares says nothing about this one.
    ["(ZZTV 815) | Nature Hour", "NH"],
    ["(ZZTV 815) | sport", "SP"],
    ["[UK] Morning Show", "MS"],
    ["UK | Kids", "KI"],
    ["  « Cinéma »  ", "CI"],
    ["Rock & Roll", "RR"],
    ["Channel-4", "C4"],
    ["éclair tv", "ÉT"],
    // Nothing but a bracketed part: its own letters and digits.
    ["(ZZTV 815)", "Z8"],
    ["(815) |", "81"],
    ["#1", "1"],
    // A quality or variant tag after the name says nothing of the channel.
    ["Daily News | HD", "DN"],
    ["ZZ | Daily News | 4K", "DN"],
    ["ZZ | Harbour One | +1", "HO"],
    ["Harbour One | (Backup)", "HO"],
    ["Harbour One | 1080p | HEVC", "HO"],
    ["HD", "HD"],
    ["ZZ | HD", "ZZ"],
    // A two-letter region before a colon is a prefix; a title with a colon is a title.
    ["ZZ: Garden Channel", "GC"],
    ["zz : garden channel", "GC"],
    ["Coast: Rescue", "CR"],
    ["QRS: Harbour", "QH"],
    ["ZZ:", "ZZ"],
    // Brackets close with their own kind, inside one another, in any script.
    ["(Source [1] extra) Nature", "NA"],
    ["【例】Harbour One", "HO"],
    ["（例）「二」Garden", "GA"],
    ["(Open Harbour", "OH"],
    ["Ünïcode Ñame", "ÜÑ"],
    // An initial is a whole character as it is read: the consonant with its vowel sign.
    ["सागर दर्शन", "साद"],
    ["📺 Harbour 🎬 One", "HO"],
    ["| - |", "?"],
    ["", "?"],
  ])("%j is %j", (name, initials) => {
    expect(channelMonogram(name)).toBe(initials);
  });
});
