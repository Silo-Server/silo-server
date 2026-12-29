package livetv

import (
	"fmt"
	"strings"
	"testing"
)

// tableRow is one guide channel, stamped onto the channels of one source:
// those in keep must keep it, those in lose must be shared_id.
type tableRow struct {
	name       string
	key        string
	names      []string
	keep, lose []string
}

// distinctNames is n unrelated made-up names of one shape.
func distinctNames(n int, shape string) []string {
	out := make([]string, n)
	for i := range n {
		out[i] = fmt.Sprintf(shape, string(rune('a'+i/26))+string(rune('a'+i%26)))
	}
	return out
}

// declaredRows are the rows whose guide declares the id once per name.
var declaredRows = map[string]bool{
	"one id declared for unrelated channels, they and others stamped": true, "stamped guide, copies that match too few of its names": true,
	"a generic word and a number, several feeds": true, "filler and a spelled number, two regions": true,
	"one word and filler, two regions": true, "glued and spaced": true, "two unrelated channels on one id": true,
	"two unrelated channels on one id, again": true, "25 event feeds on one id": true, "two regional feeds of one network": true,
	"a generic word and a number, an unknown region code": true, "filler and a spelled number, unknown region codes": true,
	"filler and a spelled number, three-letter regions": true, "one word and filler, three-letter regions": true,
	"glued and spaced, three-letter regions": true,
}

// declared reports a row whose guide declares the id once for each name,
// rather than once with all of them.
func (row tableRow) declared() bool {
	return declaredRows[row.name] || strings.HasSuffix(row.name, " declared") || strings.HasPrefix(row.name, "declared:")
}

func resemblanceTable() []tableRow {
	return []tableRow{
		{"legitimate variants", "alphasports.test", []string{"Alpha Sports"}, []string{"Alpha Sports", "Alpha Sports HD", "US: Alpha Sports FHD",
			"Alpha Sports (backup)", "Alpha Sports +1", "ALPHA SPORTS 2", "US - Alpha Sports", "[US] Alpha Sports", "Alpha Sports [East]",
			"Alpha Sports East", "Alpha Sports 4K", "Alpha Sports HEVC", "AlphaSportsHD"}, []string{"Harbor News"}},
		{"network and city", "wxyz.test", []string{"WXYZ Springfield Beta"},
			[]string{"Beta 5 Springfield", "WXYZ-DT Springfield", "Springfield Beta HD", "WXYZ", "Beta 5"}, []string{"Harbor City News"}},
		{"initials, key has them", "bnn.test", []string{"Beta News Network"}, []string{"BNN", "BNN HD", "Beta News Network"}, []string{"Harbor News"}},
		{"initials after an unknown code", "9002", []string{"Beta News Network"}, []string{"XYZ: BNN"}, []string{"XYZ: BNX"}},
		{"initials of a name after a short code", "9003", []string{"XX Great Alpine Family"}, []string{"GAF Family"}, []string{"GAX Family"}},
		{"filler in another order", "9004", []string{"The TV Network"}, []string{"Network The TV"}, []string{"The Network"}},
		{"words split elsewhere, beside filler", "9005", []string{"The Toon Town"}, []string{"Too Ntown"}, []string{"Too Mtown"}},
		{"a Han name inside a longer one", "9006", []string{"星光电影"}, []string{"超级星光电影"}, []string{"超级体育电影"}},
		{"initials, numeric key", "9001", []string{"Beta News Network"}, []string{"BNN", "BNN HD", "Beta News Network"}, []string{"Harbor News"}},
		{"spelled number as a prefix code", "9007", []string{"ONE: Toon Town"}, []string{"Town Toon 2"}, []string{"Town Lake 2"}},
		{"numerals spelled out", "gamma1.test", []string{"Gamma One"}, []string{"Gamma 1", "Gamma One HD"}, []string{"Gamma 2"}},
		{"number only, spelled out", "ch4.test", []string{"Channel Four"}, []string{"Channel Four HD", "Channel 4"}, []string{"Channel 5"}},
		{"colon after a short brand", "bnn.test", []string{"BNN"}, []string{"BNN", "BNN: Sports", "BNN: News"}, []string{"Harbor News"}},
		{"colon prefix, generic rest", "bnnworld.test", []string{"BNN World"}, []string{"BNN World"}, []string{"XYZ: World"}},
		{"short names", "zx.test", []string{"ZX"}, []string{"ZX", "ZX HD", "US: ZX", "ZXHD", "US - EN - ZX"}, []string{"Harbor News"}},
		{"one-letter name", "q.test", []string{"Q"}, []string{"Q", "Q HD"}, []string{"R"}},
		{"letters and a digit", "a4.test", []string{"A4"}, []string{"A4", "A4 +1"}, []string{"Area4", "Gala4", "Meta4", "A400"}},
		{"letters and a digit, again", "c1.test", []string{"C1"}, []string{"C1"}, []string{"Arc1", "Music1", "Classic1"}},
		{"digits only", "ch4.test", []string{"Channel 4"}, []string{"4", "Channel 4", "Channel 4 HD"}, []string{"5", "Channel 5"}},
		{"names of nothing", "kids.test", []string{"Toon Town"}, []string{"Toon Town"},
			[]string{"HD", "TV", "Channel", "Live TV HD", "(backup)", "---", "US: VIP", "The TV Network"}},
		{"generic overlap, news", "alphanews.test", []string{"Alpha News"}, []string{"Alpha News", "Alpha"}, []string{"Beta News", "Harbor News", "News"}},
		{"generic overlap, sports", "alphasports.test", []string{"Alpha Sports"}, []string{"Alpha Sports"}, []string{"Beta Sports", "Valley Sports", "Sports"}},
		{"generic overlap, east", "alphaeast.test", []string{"Alpha East"}, []string{"Alpha East"}, []string{"Beta East", "East"}},
		{"repeated words", "harbor.test", []string{"Harbor City Evening News"}, []string{"Harbor City Evening News"}, []string{"News News", "News 24 News"}},
		{"words of the key", "kids.example", []string{"Toon Town"}, []string{"Toon Town"}, []string{"Kids", "Example", "Kids 24"}},
		{"words of a long key", "sports.guide.tv", []string{"Alpha Athletics"}, []string{"Alpha Athletics"}, []string{"Beta Sports Guide", "Guide"}},
		{"a symbol", "alpha.test", []string{"Alpha"}, []string{"Alpha", "Alpha™"}, []string{"Harbor"}},
		{"Cyrillic guide, 57 Latin", "канал1.рф", []string{"Новости Города"}, []string{"Новости Города HD"}, distinctNames(57, "Station%s Daily")},
		{"bounded key, Han guide, 57 Latin", BoundKey(strings.Repeat("station.example/", 40)), []string{"星光电影"}, []string{"星光电影 HD"},
			distinctNames(57, "Station%s Daily")},
		{"numeric key, Cyrillic guide", "48213", []string{"Новости Города"}, []string{"Новости Города HD"}, []string{"Harbor News", "Novosti Goroda"}},
		{"two scripts named", "star.cn", []string{"星光电影", "Starlight Cinema"}, []string{"Starlight Cinema HD", "星光电影 HD"}, []string{"Harbor News", "体育频道"}},
		{"Cyrillic short name", "no.ru", []string{"НО"}, []string{"НО"}, []string{"Новости Города", "Кино Дом"}},
		{"no name, 57 Latin", "48213", nil, nil, distinctNames(57, "Station%s Daily")},
		{"no name, 30 news and 27 cinemas", "48213", nil, nil, append(distinctNames(30, "Town%s News"), distinctNames(27, "Town%s Cinema")...)},
		{"accents", "cafe.fr", []string{"Café Straße"}, []string{"Cafe Strasse", "CAFE STRASSE HD"}, []string{"Harbor News"}},
		{"Han copies, Latin guide", "latin.example", []string{"Ciné Étoile"}, []string{"星光电影", "星光电影 HD", "CINE ETOILE"}, []string{"Harbor News"}},
		{"Han copies and a lone Han name", "latin.example", []string{"Ciné Étoile"}, []string{"星光电影", "星光电影 HD"}, []string{"体育频道"}},
		{"two copies among 55, other script", "канал1.рф", []string{"Новости Города"}, []string{"Metro Daily", "Metro Daily HD"},
			distinctNames(55, "Station%s Daily")},
		{"one brand, two channels", "orbitcinema.test", []string{"Orbit Cinema"}, []string{"Orbit Cinema"}, []string{"Orbit Sports News"}},
		{"no name, copies win", "48213", nil, []string{"Valley Sports", "Valley Sports HD", "Valley Sports backup"}, []string{"Metro Weather"}},
		{"no name, copies tie", "48213", nil, nil, []string{"Valley Sports", "Valley Sports HD", "Metro Weather", "Metro Weather +1"}},
		{"key read without its country", "ToonTown.us", nil, []string{"Toon Town HD"}, []string{"Harbor City News"}},
		{"call sign and brand, copies", "r01.test", []string{"WXYZ", "Alpha"}, []string{"WXYZ", "WXYZ HD"}, nil},
		{"call sign and brand, a lone channel", "r02.test", []string{"WXYZ", "Alpha"}, []string{"Alpha 7"}, nil},
		{"call sign and number, copies", "r03.test", []string{"WXYZ-DT", "Alpha 7"}, []string{"Alpha 7", "Alpha 7 HD"}, nil},
		{"call sign and two words, the station under both", "r04.test", []string{"WXYZ", "Springfield Beta"}, nil, []string{"WXYZ", "Springfield Beta HD"}},
		{"four call signs and a brand, a lone channel", "r05.test", []string{"WXYZ", "WXYZ HD", "7 WXYZ", "7.1 WXYZ", "Springfield Beta"}, []string{"WXYZ"}, nil},
		{"call sign, number, brand", "r06.test", []string{"WXYZ", "7 WXYZ", "Alpha 7"}, []string{"WXYZ", "WXYZ HD"}, nil},
		{"five names, copies", "r07.test", []string{"WXYZ", "WXYZ-DT", "7 WXYZ", "Alpha 7", "Springfield News"}, []string{"WXYZ", "WXYZ-DT"}, nil},
		{"bilingual names, copies", "r08.test", []string{"News One", "Nouvelles", "News 1 HD"}, []string{"News One", "News 1 HD"}, nil},
		{"English and French", "r09.test", []string{"Northern Cinema", "Cinéma du Nord"}, []string{"Northern Cinema", "Northern Cinema HD"}, nil},
		{"English and Spanish", "r10.test", []string{"Valley Sports", "Deportes del Valle"}, []string{"Valley Sports", "Valley Sports HD"}, nil},
		{"short initials", "r11.test", []string{"BNN", "Beta International News Network"}, []string{"BNN", "BNN HD"}, nil},
		{"brand and expansion", "r12.test", []string{"BetaNet", "Beta Television Network"}, []string{"BetaNet", "BetaNet HD"}, nil},
		{"initials with a number, copies", "r13.test", []string{"BN24", "Beta News 24"}, []string{"BN24", "BN24 HD"}, nil},
		{"generic words and East", "r14.test", []string{"World News", "World News HD", "World News East"}, []string{"World News", "World News HD"}, nil},
		{"generic words and East, again", "r15.test", []string{"Comedy Central", "Comedy Central East"}, []string{"Comedy Central", "Comedy Central HD"}, nil},
		{"generic words and Plus", "r16.test", []string{"Classic Movies", "Classic Movies Plus"}, []string{"Classic Movies", "Classic Movies HD"}, nil},
		{"a nickname", "r17.test", []string{"Orbit Cinema", "Orbit Cinema HD", "ORB"}, []string{"Orbit Cinema", "Orbit Cinema HD"}, nil},
		{"call sign, number, brand, copies", "r18.test", []string{"WXYZ", "7", "Alpha"}, []string{"WXYZ", "WXYZ HD"}, nil},
		{"two and one", "r19.test", []string{"Alpha", "Alpha East", "Orion"}, []string{"Alpha", "Alpha HD"}, nil},
		{"numbered sister channels declared", "r20.test", []string{"Valley Sports 1", "Valley Sports 2", "Valley Sports 3", "Valley Sports 4", "Valley Sports 5", "Valley Sports 6", "Valley Sports 7", "Valley Sports 8", "Valley Sports 9", "Valley Sports 10"}, nil, []string{"Valley Sports 1", "Valley Sports 2", "Valley Sports 3"}},
		{"a trailing country code declared", "r21.test", []string{"Alpha US", "Beta US", "Gamma US", "Delta US", "Echo US", "Foxtrot US", "Golf US", "Hotel US"}, nil, []string{"Alpha US", "Beta US", "Gamma US"}},
		{"a Spanish common word declared", "r22.test", []string{"Cine Norte", "Cine Sur", "Cine Accion", "Cine Terror", "Cine Clasico", "Cine Estelar"}, nil, []string{"Cine Norte", "Cine Sur", "Cine Accion"}},
		{"a Spanish article declared", "r23.test", []string{"La Voz", "La Red", "La Sexta", "La Estrella", "La Palma"}, nil, []string{"La Voz", "La Red", "La Sexta"}},
		{"an Arabic article declared", "r24.test", []string{"Al Noor", "Al Shams", "Al Qamar", "Al Bahr", "Al Fajr"}, nil, []string{"Al Noor", "Al Shams", "Al Qamar"}},
		{"a bridge chain declared", "r25.test", []string{"Alpha", "Alpha Beta", "Beta Gamma", "Gamma Delta", "Delta Echo"}, nil, []string{"Alpha", "Delta Echo"}},
		{"a Han bridge declared", "r26.test", []string{"电影", "星光电影", "北方电影", "黄金电影", "都市电影", "经典电影"}, nil, []string{"星光电影", "北方电影", "黄金电影"}},
		{"one channel per script declared", "r27.test", []string{"Toon Town", "Новости Города", "星光电影", "Αθήνα Ειδήσεις", "أخبار المدينة", "חדשות העיר", "ข่าวเมือง", "도시 뉴스"}, nil, []string{"Toon Town", "Новости Города"}},
		{"declared: copies that match most declarations", "r28.test", []string{"Alpha", "Beta", "Gamma"}, []string{"Alpha Beta", "Alpha Beta HD"}, []string{"Delta"}},
		{"no name, numbered sister channels", "48213", nil, nil, []string{"Gamma 1", "Gamma 2"}},
		{"other script, numbered sister channels", "канал1.рф", []string{"Новости Города"}, nil, []string{"Gamma 1", "Gamma 2"}},
		{"no name, a feed number is a copy", "48213", nil, []string{"Valley Sports", "Valley Sports 2"}, []string{"Metro Weather"}},
		{"numeric key, Latin guide, Han copies", "48213", []string{"Star Movies"}, []string{"星光电影", "星光电影 HD"}, []string{"Harbor Daily"}},
		{"one id declared for unrelated channels, they and others stamped", "stamped.example", []string{"Toon Town", "Valley Sports", "Cine Norte", "Harbor City News", "Metro Weather", "Orbit Music", "Kiddo Land", "Alpha Drama", "Beta Comedy", "Gamma Docs", "Delta Shop", "Echo Faith", "Foxtrot Racing", "Golf Life", "Hotel Travel", "India Food"}, nil,
			[]string{"Toon Town", "Valley Sports HD", "Cine Norte", "Harbor City News", "Metro Weather", "Orbit Music", "Kiddo Land",
				"Alpha Drama", "Zulu News", "Yankee Movies"}},
		{"stamped guide, copies that match too few of its names", "stamped.example", []string{"Toon Town", "Valley Sports", "Cine Norte"}, nil,
			[]string{"Toon Town", "Toon Town HD", "Harbor City News"}},
		{"many names of one station", "wxyz.test", []string{"WXYZ", "WXYZ-DT", "7", "Springfield Beta 7", "WXYZ Springfield"},
			[]string{"WXYZ", "WXYZ-DT HD", "Springfield Beta"}, []string{"Harbor City News"}},
		{"variants of one name", "alpha.test", []string{"Alpha", "Alpha HD", "Alpha Sports East"}, []string{"Alpha", "Alpha Sports East HD"},
			[]string{"Beta Weather"}},
		{"a generic word and a number, several feeds", "ch7.test", []string{"UK: Channel 7 FHD", "UK: Channel 7 HD", "UK: Channel 7 SD",
			"UK: Channel 7 HEVC HB (1080p)", "UK: Channel 7 HEVC LB (1080p)", "UK: Channel 7 Capital SD"},
			[]string{"UK: Channel 7 FHD", "UK: Channel 7 HD", "UK: Channel 7 SD"}, nil},
		{"filler and a spelled number, two regions", "tvone.test", []string{"UK: TV ONE", "UK TV ONE (DTV)", "US: TV ONE"},
			[]string{"UK: TV ONE", "US: TV ONE"}, nil},
		{"one word and filler, two regions", "grub.test", []string{"UK: GRUB NETWORK", "UK GRUB NETWORK (B2)", "US: GRUB NETWORK", "UK GRUB NETWORK (H2)"},
			[]string{"UK: GRUB NETWORK", "US: GRUB NETWORK"}, nil},
		{"glued and spaced", "zaptv.test", []string{"UK: ZAP TV", "US: ZAPTV", "UK ZAPTV EAST (D2)"}, []string{"UK: ZAP TV", "US: ZAPTV"}, nil},
		{"a generic word and a number, an unknown region code", "ch7q.test", []string{"QQQ: Channel 7 FHD", "QQQ: Channel 7 HD",
			"QQQ: Channel 7 HEVC HB (1080p)", "QQQ: Channel 7 Capital SD"}, []string{"QQQ: Channel 7 FHD", "QQQ: Channel 7 HD"}, nil},
		{"filler and a spelled number, unknown region codes", "tvoneq.test", []string{"QQQ: TV ONE", "QQQ TV ONE (DTV)", "RRR: TV ONE"},
			[]string{"QQQ: TV ONE", "RRR: TV ONE"}, nil},
		{"filler and a spelled number, three-letter regions", "tvone3.test", []string{"USA: TV ONE", "USA TV ONE (DTV)", "CAN: TV ONE"},
			[]string{"USA: TV ONE", "CAN: TV ONE"}, nil},
		{"one word and filler, three-letter regions", "grub3.test", []string{"USA: GRUB NETWORK", "USA GRUB NETWORK (B2)", "CAN: GRUB NETWORK",
			"USA GRUB NETWORK (H2)"}, []string{"USA: GRUB NETWORK", "CAN: GRUB NETWORK"}, nil},
		{"glued and spaced, three-letter regions", "zaptv3.test", []string{"USA: ZAP TV", "CAN: ZAPTV", "USA ZAPTV EAST (D2)"},
			[]string{"USA: ZAP TV", "CAN: ZAPTV"}, nil},
		{"two unrelated channels on one id", "kick.test", []string{"CO: KICK SPORTS+", "CO: CAFE TV"}, nil, []string{"CO: KICK SPORTS+", "CO: CAFE TV"}},
		{"two unrelated channels on one id, again", "eleven.test", []string{"UK: ELEVEN ARENA NETWORK", "UK: NEXT TIER SPORTS"}, nil,
			[]string{"UK: ELEVEN ARENA NETWORK", "UK: NEXT TIER SPORTS"}},
		{"25 event feeds on one id", "events.test", []string{"(UK) (Feed 001) | Metro League | ClubAa vs. ClubAb (12/08 20:00)", "(UK) (Feed 002) | Metro League | ClubAc vs. ClubAd (12/08 20:00)", "(UK) (Feed 003) | Metro League | ClubAe vs. ClubAf (12/08 20:00)", "(UK) (Feed 004) | Metro League | ClubAg vs. ClubAh (12/08 20:00)", "(UK) (Feed 005) | Metro League | ClubAi vs. ClubAj (12/08 20:00)", "(UK) (Feed 006) | Metro League | ClubAk vs. ClubAl (12/08 20:00)", "(UK) (Feed 007) | Metro League | ClubAm vs. ClubAn (12/08 20:00)", "(UK) (Feed 008) | Metro League | ClubAo vs. ClubAp (12/08 20:00)", "(UK) (Feed 009) | Metro League | ClubAq vs. ClubAr (12/08 20:00)", "(UK) (Feed 010) | Metro League | ClubAs vs. ClubAt (12/08 20:00)", "(UK) (Feed 011) | Metro League | ClubAu vs. ClubAv (12/08 20:00)", "(UK) (Feed 012) | Metro League | ClubAw vs. ClubAx (12/08 20:00)", "(UK) (Feed 013) | Metro League | ClubAy vs. ClubAz (12/08 20:00)", "(UK) (Feed 014) | Metro League | ClubBa vs. ClubBb (12/08 20:00)", "(UK) (Feed 015) | Metro League | ClubBc vs. ClubBd (12/08 20:00)", "(UK) (Feed 016) | Metro League | ClubBe vs. ClubBf (12/08 20:00)", "(UK) (Feed 017) | Metro League | ClubBg vs. ClubBh (12/08 20:00)", "(UK) (Feed 018) | Metro League | ClubBi vs. ClubBj (12/08 20:00)", "(UK) (Feed 019) | Metro League | ClubBk vs. ClubBl (12/08 20:00)", "(UK) (Feed 020) | Metro League | ClubBm vs. ClubBn (12/08 20:00)", "(UK) (Feed 021) | Metro League | ClubBo vs. ClubBp (12/08 20:00)", "(UK) (Feed 022) | Metro League | ClubBq vs. ClubBr (12/08 20:00)", "(UK) (Feed 023) | Metro League | ClubBs vs. ClubBt (12/08 20:00)", "(UK) (Feed 024) | Metro League | ClubBu vs. ClubBv (12/08 20:00)", "(UK) (Feed 025) | Metro League | ClubBw vs. ClubBx (12/08 20:00)"}, nil, []string{"(UK) (Feed 001) | Metro League | ClubAa vs. ClubAb (12/08 20:00)", "(UK) (Feed 002) | Metro League | ClubAc vs. ClubAd (12/08 20:00)", "(UK) (Feed 003) | Metro League | ClubAe vs. ClubAf (12/08 20:00)", "(UK) (Feed 004) | Metro League | ClubAg vs. ClubAh (12/08 20:00)", "(UK) (Feed 005) | Metro League | ClubAi vs. ClubAj (12/08 20:00)", "(UK) (Feed 006) | Metro League | ClubAk vs. ClubAl (12/08 20:00)", "(UK) (Feed 007) | Metro League | ClubAm vs. ClubAn (12/08 20:00)", "(UK) (Feed 008) | Metro League | ClubAo vs. ClubAp (12/08 20:00)", "(UK) (Feed 009) | Metro League | ClubAq vs. ClubAr (12/08 20:00)", "(UK) (Feed 010) | Metro League | ClubAs vs. ClubAt (12/08 20:00)", "(UK) (Feed 011) | Metro League | ClubAu vs. ClubAv (12/08 20:00)", "(UK) (Feed 012) | Metro League | ClubAw vs. ClubAx (12/08 20:00)", "(UK) (Feed 013) | Metro League | ClubAy vs. ClubAz (12/08 20:00)", "(UK) (Feed 014) | Metro League | ClubBa vs. ClubBb (12/08 20:00)", "(UK) (Feed 015) | Metro League | ClubBc vs. ClubBd (12/08 20:00)", "(UK) (Feed 016) | Metro League | ClubBe vs. ClubBf (12/08 20:00)", "(UK) (Feed 017) | Metro League | ClubBg vs. ClubBh (12/08 20:00)", "(UK) (Feed 018) | Metro League | ClubBi vs. ClubBj (12/08 20:00)", "(UK) (Feed 019) | Metro League | ClubBk vs. ClubBl (12/08 20:00)", "(UK) (Feed 020) | Metro League | ClubBm vs. ClubBn (12/08 20:00)", "(UK) (Feed 021) | Metro League | ClubBo vs. ClubBp (12/08 20:00)", "(UK) (Feed 022) | Metro League | ClubBq vs. ClubBr (12/08 20:00)", "(UK) (Feed 023) | Metro League | ClubBs vs. ClubBt (12/08 20:00)", "(UK) (Feed 024) | Metro League | ClubBu vs. ClubBv (12/08 20:00)", "(UK) (Feed 025) | Metro League | ClubBw vs. ClubBx (12/08 20:00)"}},
		{"two regional feeds of one network", "televisa.test", []string{"MEX: TELEVISA CITY(KABC)", "LAT: TELEVISA WEST"},
			[]string{"MEX: TELEVISA CITY(KABC)", "LAT: TELEVISA WEST"}, nil},
		{"declared: copies mixing a number with none, a guide of another number", "gamma.test", []string{"Gamma 2", "Gamma Two HD", "Other News"},
			[]string{"Gamma"}, []string{"Gamma 1", "Gamma 1 HD"}},
		{"32 variants of one name, worded differently", "abgd.test", []string{"Alpha Beta Gamma Delta"},
			distinctNames(maxCopyNames, "Alpha Beta Gamma Delta Q%s"), nil},
		{"33 variants of one name, worded differently", "abgd.test", []string{"Alpha Beta Gamma Delta"},
			nil, distinctNames(maxCopyNames+1, "Alpha Beta Gamma Delta Q%s")},
		{"a place word after a generic core declared", "ch7.test", []string{"XX: Channel 7 FHD", "XX: Channel 7 HD", "XX: Channel 7 SD",
			"XX: Channel 7 HEVC HB (1080p)", "XX: Channel 7 HEVC LB (1080p)", "XX: Channel 7 Capital SD", "XX: Channel 7 Midlands FHD", "XX: Channel 7 North FHD"},
			[]string{"XX: Channel 7 FHD", "XX: Channel 7 HD", "XX: Channel 7 SD"}, nil},
		{"the same, five declarations declared", "ch7.test", []string{"XX: Channel 7 FHD", "XX: Channel 7 HD", "XX: Channel 7 SD",
			"XX: Channel 7 HEVC HB (1080p)", "XX: Channel 7 HEVC LB (1080p)"},
			[]string{"XX: Channel 7 FHD", "XX: Channel 7 HD", "XX: Channel 7 SD"}, nil},
		{"a family and two strays declared", "zed.test", []string{"XXX: ZED CHANNEL EAST", "YYY: ZED CHANNEL", "XX ZED CHANNEL (B2)",
			"XX ZED CHANNEL (DTV)", "XX POKERZONE (D2)", "XX TOTS JR (H2)"},
			[]string{"XXX: ZED CHANNEL EAST", "YYY: ZED CHANNEL"}, nil},
		{"a family and one stray declared", "toon.test", []string{"XXX: TOON NETWORK EAST", "YYY: TOON NETWORK", "XX TOON NETWORK (B2)",
			"XX TOON NETWORK (DTV)", "HOOPS LEAGUE PASS 3 (F)"},
			[]string{"XXX: TOON NETWORK EAST", "YYY: TOON NETWORK"}, nil},
		{"a stray's own channel stamped declared", "zed.test", []string{"XXX: ZED CHANNEL EAST", "YYY: ZED CHANNEL", "XX ZED CHANNEL (B2)",
			"XX ZED CHANNEL (DTV)", "XX POKERZONE (D2)", "XX TOTS JR (H2)"},
			[]string{"YYY: ZED CHANNEL"}, []string{"XX: POKERZONE", "TOTS JR"}},
		{"initials among three declarations declared", "pqn.test", []string{"XXX: PLAY QUIZ NETWORK", "YYY: PQN", "XX PLAY QUIZ NETWORK (B2)"},
			[]string{"XXX: PLAY QUIZ NETWORK", "YYY: PQN"}, nil},
		{"a glued generic suffix declared", "hbk.test", []string{"XX: HBK", "XX: HBKTV"}, []string{"XX: HBK", "XX: HBKTV"}, nil},
		{"four feeds of one event declared", "lga.test", []string{"LGA 01: Reds vs. Blues (12.7 8:15 PM ET)", "LGA 02: Reds vs. Blues (12.7 8:15 PM ET)",
			"LGA 03: 4K Reds vs. Blues (12.7 8:15 PM ET)", "LGA SD 01: Reds vs. Blues (12.7 8:15 PM ET)"},
			[]string{"LGA SD 01:", "LGA 01:", "LGA 02:", "LGA 03:"}, nil},
		{"two unrelated names, a short one declared", "ant.test", []string{"MEX: A+", "MEX: ANTENNA 9 WORLD"}, nil, []string{"MEX: A+", "MEX: ANTENNA 9 WORLD"}},
		{"two unrelated names, a plural and a singular declared", "stars.test", []string{"LAT: THE STARS", "DR: STAR TV"}, nil, []string{"LAT: THE STARS", "DR: STAR TV"}},
		{"one word with filler around it declared", "stars.test", []string{"LAT: THE STARS", "DR: STARS TV"}, []string{"LAT: THE STARS", "DR: STARS TV"}, nil},
		{"three feeds and five place words, a known code declared", "ch7.test", []string{"UK: Channel 7 FHD", "UK: Channel 7 HD", "UK: Channel 7 SD",
			"UK: Channel 7 Capital SD", "UK: Channel 7 Midlands FHD", "UK: Channel 7 North FHD", "UK: Channel 7 Wales HD", "UK: Channel 7 Border SD"},
			[]string{"UK: Channel 7 FHD", "UK: Channel 7 HD", "UK: Channel 7 SD"}, nil},
		{"a stray's own channel alone declared", "zed.test", []string{"XXX: ZED CHANNEL EAST", "YYY: ZED CHANNEL", "XX ZED CHANNEL (B2)",
			"XX ZED CHANNEL (DTV)", "XX POKERZONE (D2)", "XX TOTS JR (H2)"}, nil, []string{"XX: POKERZONE"}},
		{"feeds of two events declared", "lga.test", []string{"LGA 01: Reds vs. Blues (12.7 8:15 PM ET)", "LGA 02: Greens vs. Golds (12.7 8:15 PM ET)",
			"LGA 03: Whites vs. Blacks (12.7 9:15 PM ET)"}, nil, []string{"LGA 01:", "LGA 02:", "LGA 03:"}},
		{"numbered sisters with one word after the label declared", "lga.test", []string{"LGA 01: Reds", "LGA 02: Reds"}, nil, []string{"LGA 01:", "LGA 02:"}},
		{"copies told apart by numbers", "alpha.test", []string{"Alpha"}, []string{"Alpha 1", "Alpha 2", "Alpha Beta 2", "Alpha Beta 2 HD"}, nil},
		{"copies told apart by numbers, the other order", "alpha.test", []string{"Alpha"}, []string{"Alpha 2", "Alpha 1", "Alpha Beta 2", "Alpha Beta 2 HD"}, nil},
		{"two short brands before a generic name", "bnnnews.test", []string{"BNN: News"}, []string{"BNN: News"}, []string{"XYZ: News"}},
		{"a number named two ways declared", "ch4.test", []string{"Channel 4", "4"}, []string{"Channel 4"}, nil},
		{"a code and a word in either place", "alpha.test", []string{"Alpha"}, []string{"BNN: Alpha", "Alpha BNN", "Gamma Alpha", "Gamma Alpha HD"}, nil},
		{"a code and a word in either place, the other order", "alpha.test", []string{"Alpha"}, []string{"Alpha BNN", "BNN: Alpha", "Gamma Alpha", "Gamma Alpha HD"}, nil},
		{"a family half of the declarations, one a glued abbreviation declared", "zyx.test", []string{"XXX: ZYX NETWORK", "XX FLAVORMADE (F)",
			"XX ZYXN (DTV)", "XX SPORTSONE (D2)", "YYY: ZYX NETWORK", "XXX: ZYX NETWORK (HD 5.1)"},
			[]string{"XXX: ZYX NETWORK", "XXX: ZYX NETWORK (HD 5.1)", "YYY: ZYX NETWORK"}, nil},
		{"a family of exactly half against unrelated strays declared", "zyx.test", []string{"XXX: ZYX NETWORK", "XX FLAVORMADE (F)",
			"XX QUILLTOWN (DTV)", "XX SPORTSONE (D2)", "YYY: ZYX NETWORK", "XXX: ZYX NETWORK (HD 5.1)"},
			[]string{"XXX: ZYX NETWORK", "XXX: ZYX NETWORK (HD 5.1)", "YYY: ZYX NETWORK"}, nil},
		{"a plural and a longer form declared", "daytime.test", []string{"XXX: DAYTIME MOVIES", "YYY: DAYTIME MOVIE NETWORK",
			"XX DAYTIME MOVIE NETWORK (B2)", "XX DAYTIME MOVIE NETWORK (H2)"},
			[]string{"XXX: DAYTIME MOVIES", "YYY: DAYTIME MOVIE NETWORK"}, nil},
		{"initials of part of a name declared", "gaf.test", []string{"XXX: GAF FAMILY", "XX GREAT ALPINE FAMILY (B2)",
			"XX GREAT ALPINE FAMILY (H2)", "YYY: GAF FAMILY"},
			[]string{"XXX: GAF FAMILY", "YYY: GAF FAMILY"}, nil},
		{"two local stations of one network declared", "abc.test", []string{"SD | LAKE CITY | ABC KAAA", "TX | RIVERTON | ABC 4 KBBB"},
			nil, []string{"SD | LAKE CITY | ABC KAAA", "TX | RIVERTON | ABC 4 KBBB"}},
		{"numbered feeds with no event declared", "streamco.test", []string{"STREAMCO SPORTS 096:", "STREAMCO SPORTS 097:", "STREAMCO SPORTS 098:", "STREAMCO SPORTS 099:"},
			nil, []string{"STREAMCO SPORTS 096:", "STREAMCO SPORTS 097:", "STREAMCO SPORTS 098:", "STREAMCO SPORTS 099:"}},
		{"a family of half against strays that resemble each other declared", "zyx.test", []string{"XXX: ZYX NETWORK", "XXX: ZYX NETWORK HD",
			"XX FLAVORMADE", "XX FLAVORMADE PLUS"}, nil, []string{"XXX: ZYX NETWORK", "XXX: ZYX NETWORK HD"}},
		{"a family of half against one stray declared", "zyx.test", []string{"XXX: ZYX NETWORK", "XX FLAVORMADE"}, nil, []string{"XXX: ZYX NETWORK", "XX FLAVORMADE"}},
		{"initials with another last word declared", "gaf.test", []string{"XXX: GAF SPORTS", "XX GREAT ALPINE FAMILY (B2)"}, nil, []string{"XXX: GAF SPORTS", "XX GREAT ALPINE FAMILY (B2)"}},
		{"a plural of a distinctive word", "star.test", []string{"Starlight Cinemas"}, []string{"Starlight Cinemas"}, []string{"Starlights"}},
	}
}

// The resemblance rule over names chosen to break it: every row's outcome
// is the one decided.
func TestTheResemblanceTable(t *testing.T) {
	for _, row := range resemblanceTable() {
		var channels []MappableChannel
		want := map[string]GuideMatch{}
		for i, name := range append(append([]string(nil), row.keep...), row.lose...) {
			id := fmt.Sprint(row.name, "/", i)
			channels = append(channels, MappableChannel{ID: id, SourceID: "s1", GuideID: row.key, Name: name})
			want[id] = GuideMatchSharedID
			if i < len(row.keep) {
				want[id] = GuideMatchID
			}
		}
		g := GuideChannel{Key: row.key, DisplayNames: row.names, Declarations: 1, Declared: row.names[:min(1, len(row.names))]}
		if row.declared() {
			g.Declarations, g.Declared = len(row.names), row.names
		}
		got := MatchGuide("g1", channels, []GuideChannel{g})
		var wrong []string
		for _, c := range channels {
			if got[c.ID].Match != want[c.ID] {
				wrong = append(wrong, fmt.Sprintf("%q %s", c.Name, got[c.ID].Match))
			}
		}
		if len(wrong) > 0 {
			t.Errorf("%s: %s", row.name, strings.Join(wrong, ", "))
		}
	}
}
