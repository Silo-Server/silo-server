package nfo

import (
	"testing"
	"unicode/utf16"

	"golang.org/x/text/encoding/charmap"
)

func latin1(t *testing.T, s string) string {
	t.Helper()
	encoded, err := charmap.ISO8859_1.NewEncoder().String(s)
	if err != nil {
		t.Fatalf("encode ISO-8859-1: %v", err)
	}
	return encoded
}

func utf16WithBOM(s string, bigEndian bool) string {
	units := utf16.Encode([]rune(s))
	out := make([]byte, 0, 2+2*len(units))
	if bigEndian {
		out = append(out, 0xFE, 0xFF)
	} else {
		out = append(out, 0xFF, 0xFE)
	}
	for _, u := range units {
		if bigEndian {
			out = append(out, byte(u>>8), byte(u))
		} else {
			out = append(out, byte(u), byte(u>>8))
		}
	}
	return string(out)
}

// Real-world NFO files that Kodi and Jellyfin read must not count as absent:
// legacy charsets, HTML entities, stray ampersands, non-numeric numbers, and
// the link-only and legacy id forms.
func TestParseNFOData_RealWorldForms(t *testing.T) {
	t.Parallel()

	type want struct {
		title, overview, typ string
		year                 int
		tmdb, imdb, tvdb     string
		linkOnly             bool
	}
	tests := []struct {
		name    string
		data    func(t *testing.T) string
		want    want
		wantErr bool
	}{
		{
			name: "windows-1252 prolog",
			data: func(t *testing.T) string {
				return latin1(t, `<?xml version="1.0" encoding="windows-1252"?>`+
					`<movie><title>Amélie</title><uniqueid type="tmdb">194</uniqueid></movie>`)
			},
			want: want{title: "Amélie", typ: typeMovie, tmdb: "194"},
		},
		{
			name: "undeclared Latin-1 bytes read as Windows-1252",
			data: func(t *testing.T) string {
				return latin1(t, `<movie><title>Crème brûlée</title></movie>`)
			},
			want: want{title: "Crème brûlée", typ: typeMovie},
		},
		{
			name: "UTF-16 little-endian with BOM",
			data: func(*testing.T) string {
				return utf16WithBOM(`<?xml version="1.0" encoding="UTF-16"?><movie><title>Ægir</title></movie>`, false)
			},
			want: want{title: "Ægir", typ: typeMovie},
		},
		{
			name: "UTF-8 text under a stale ISO-8859-1 declaration stays UTF-8",
			data: func(*testing.T) string {
				return `<?xml version="1.0" encoding="ISO-8859-1"?><movie><title>Amélie</title></movie>`
			},
			want: want{title: "Amélie", typ: typeMovie},
		},
		{
			name: "a control byte before a stale legacy declaration does not hide it",
			data: func(*testing.T) string {
				return "\x00" + `<?xml version="1.0" encoding="windows-1252"?><movie><title>Amélie</title></movie>`
			},
			want: want{title: "Amélie", typ: typeMovie},
		},
		{
			name: "an HTML <br> in a plot keeps the text after it",
			data: func(*testing.T) string { return `<movie><title>X</title><plot>Line one<br>Line two</plot></movie>` },
			want: want{title: "X", overview: "Line oneLine two", typ: typeMovie},
		},
		{
			name: "HTML entity",
			data: func(*testing.T) string {
				return `<movie><title>L&eacute;on</title><plot>caf&eacute; &amp; cr&egrave;me</plot></movie>`
			},
			want: want{title: "Léon", overview: "café & crème", typ: typeMovie},
		},
		{
			name: "bare ampersand",
			data: func(*testing.T) string {
				return `<movie><title>Tom & Jerry</title><plot>A & B</plot></movie>`
			},
			want: want{title: "Tom & Jerry", overview: "A & B", typ: typeMovie},
		},
		{
			name: "non-numeric year keeps the other fields",
			data: func(*testing.T) string {
				return `<movie><title>Inception</title><year>TBD</year><premiered>2010-07-16</premiered>` +
					`<actor><name>Leonardo DiCaprio</name><order>first</order></actor>` +
					`<uniqueid type="tmdb">27205</uniqueid></movie>`
			},
			want: want{title: "Inception", typ: typeMovie, year: 2010, tmdb: "27205"},
		},
		{
			name:    "truncated XML is still an error",
			data:    func(*testing.T) string { return `<movie><title>Broken` },
			wantErr: true,
		},
		{
			name:    "plain text without a provider link",
			data:    func(*testing.T) string { return "not xml at all" },
			wantErr: true,
		},
		{
			name: "URL-only TMDB movie link",
			data: func(*testing.T) string { return "https://www.themoviedb.org/movie/78-blade-runner\n" },
			want: want{typ: typeMovie, tmdb: "78", linkOnly: true},
		},
		{
			name: "URL-only TMDB TV link",
			data: func(*testing.T) string { return "https://www.themoviedb.org/tv/1396-breaking-bad?language=en-US" },
			want: want{typ: typeSeries, tmdb: "1396", linkOnly: true},
		},
		{
			name: "URL-only IMDb link leaves the type open",
			data: func(*testing.T) string { return "http://www.imdb.com/title/tt0083658/" },
			want: want{imdb: "tt0083658", linkOnly: true},
		},
		{
			name: "URL-only TVDB link with seriesid",
			data: func(*testing.T) string {
				return "https://thetvdb.com/index.php?tab=episode&seriesid=121361&seasonid=364731&id=3254641"
			},
			want: want{typ: typeSeries, tvdb: "121361", linkOnly: true},
		},
		{
			name: "URL-only lookalike domains are not provider links",
			data: func(*testing.T) string {
				return "https://evilthemoviedb.org/movie/603 http://xthetvdb.com/series/81189"
			},
			wantErr: true,
		},
		{
			name: "URL-only movie and TV links together keep only IMDb",
			data: func(*testing.T) string {
				return "https://www.themoviedb.org/movie/78 https://www.themoviedb.org/tv/1396 https://www.imdb.com/title/tt0083658/"
			},
			want: want{imdb: "tt0083658", linkOnly: true},
		},
		{
			name: "hybrid movie: XML then IMDb link",
			data: func(*testing.T) string {
				return "<movie><title>The Godfather</title></movie>\nhttps://www.imdb.com/title/tt0068646/\n"
			},
			want: want{title: "The Godfather", typ: typeMovie, imdb: "tt0068646"},
		},
		{
			name: "hybrid uniqueid wins over the trailing link",
			data: func(*testing.T) string {
				return `<movie><title>X</title><uniqueid type="imdb">tt0000001</uniqueid></movie>` +
					"\nhttps://www.imdb.com/title/tt0000002/"
			},
			want: want{title: "X", typ: typeMovie, imdb: "tt0000001"},
		},
		{
			name: "legacy movie <id> with an IMDb id",
			data: func(*testing.T) string { return `<movie><title>X</title><id>tt0111161</id></movie>` },
			want: want{title: "X", typ: typeMovie, imdb: "tt0111161"},
		},
		{
			name: "legacy tvshow numeric <id> names no provider",
			data: func(*testing.T) string { return `<tvshow><title>Show</title><id>81189</id></tvshow>` },
			want: want{title: "Show", typ: typeSeries},
		},
		{
			name: "uniqueid wins over id elements",
			data: func(*testing.T) string {
				return `<movie><title>X</title><tmdbid>1</tmdbid><uniqueid type="tmdb">2</uniqueid><id>tt0000003</id><uniqueid type="imdb">tt0000004</uniqueid></movie>`
			},
			want: want{title: "X", typ: typeMovie, tmdb: "2", imdb: "tt0000004"},
		},
		{
			name: "uniqueid type aliases",
			data: func(*testing.T) string {
				return `<tvshow><title>Show</title><uniqueid type="TheMovieDB">1396</uniqueid>` +
					`<uniqueid type="TheTVDB">81189</uniqueid><uniqueid type="IMDB">tt0903747</uniqueid></tvshow>`
			},
			want: want{title: "Show", typ: typeSeries, tmdb: "1396", imdb: "tt0903747", tvdb: "81189"},
		},
		{
			name: "a malformed stronger id does not block a valid weaker form",
			data: func(*testing.T) string {
				return `<movie><title>X</title><uniqueid type="tmdb" default="true">N/A</uniqueid>` +
					`<uniqueid type="imdb">none</uniqueid><tmdbid>603</tmdbid><id>tt0133093</id></movie>`
			},
			want: want{title: "X", typ: typeMovie, tmdb: "603", imdb: "tt0133093"},
		},
		{
			name: "a zero placeholder id does not block a valid weaker form",
			data: func(*testing.T) string {
				return `<tvshow><title>X</title><uniqueid type="tmdb" default="true">0</uniqueid>` +
					`<uniqueid type="tvdb">000</uniqueid><tmdbid>1396</tmdbid><tvdbid>81189</tvdbid></tvshow>`
			},
			want: want{title: "X", typ: typeSeries, tmdb: "1396", tvdb: "81189"},
		},
		{
			name: "default uniqueid wins over an earlier one of the same type",
			data: func(*testing.T) string {
				return `<movie><title>X</title><uniqueid type="tmdb">1</uniqueid><uniqueid type="tmdb" default="true">2</uniqueid></movie>`
			},
			want: want{title: "X", typ: typeMovie, tmdb: "2"},
		},
		{
			name: "episodeguide JSON",
			data: func(*testing.T) string {
				return `<tvshow><title>Show</title><episodeguide>{"tvdb": "81189", "tmdb": 1396, "imdb": "tt0903747"}</episodeguide></tvshow>`
			},
			want: want{title: "Show", typ: typeSeries, tmdb: "1396", imdb: "tt0903747", tvdb: "81189"},
		},
		{
			name: "episodeguide TVDB API URL",
			data: func(*testing.T) string {
				return `<tvshow><title>Show</title><episodeguide><url cache="76156.xml">http://thetvdb.com/api/1D62F2F90030C444/series/76156/all/en.zip</url></episodeguide></tvshow>`
			},
			want: want{title: "Show", typ: typeSeries, tvdb: "76156"},
		},
		{
			name: "episodeguide TVDB v3 login URL",
			data: func(*testing.T) string {
				return `<tvshow><title>Show</title><episodeguide><url post="yes" cache="auth.json">https://api.thetvdb.com/login?{&quot;apikey&quot;:&quot;k&quot;,&quot;id&quot;:121361}|Content-Type=application/json</url></episodeguide></tvshow>`
			},
			want: want{title: "Show", typ: typeSeries, tvdb: "121361"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, err := parseNFOData([]byte(tc.data(t)))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseNFOData() = %#v, want error", p)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseNFOData() error = %v", err)
			}
			got := want{
				title: p.Title, overview: p.Overview, typ: p.Type, year: p.Year,
				tmdb: p.TmdbID, imdb: p.ImdbID, tvdb: p.TvdbID, linkOnly: p.LinkOnly,
			}
			if got != tc.want {
				t.Errorf("parsed = %+v\nwant     %+v", got, tc.want)
			}
		})
	}
}
