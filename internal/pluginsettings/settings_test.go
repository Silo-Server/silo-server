package pluginsettings

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/logredact"
)

func TestMerge(t *testing.T) {
	fields := Fields{Public: []string{"priority", "topic"}, Secret: []string{"token"}}
	stored := map[string]any{"topic": "alerts", "token": "s3cret", "priority": float64(3)}
	for _, tc := range []struct {
		name    string
		stored  map[string]any
		write   map[string]any
		clear   []string
		want    map[string]any
		wantErr bool
	}{
		{name: "create", write: map[string]any{"topic": "alerts", "token": "s3cret"}, want: map[string]any{"topic": "alerts", "token": "s3cret"}},
		// The editor never sees the secret, so it sends it blank.
		{name: "blank secret keeps the stored one", stored: stored, write: map[string]any{"topic": "news", "token": ""},
			want: map[string]any{"topic": "news", "token": "s3cret", "priority": float64(3)}},
		{name: "null secret keeps the stored one", stored: stored, write: map[string]any{"token": nil},
			want: stored},
		{name: "new secret replaces it", stored: stored, write: map[string]any{"token": "n3w"},
			want: map[string]any{"topic": "alerts", "token": "n3w", "priority": float64(3)}},
		{name: "null removes a plain field", stored: stored, write: map[string]any{"priority": nil},
			want: map[string]any{"topic": "alerts", "token": "s3cret"}},
		{name: "clear removes a secret", stored: stored, clear: []string{"token"},
			want: map[string]any{"topic": "alerts", "priority": float64(3)}},
		// A plugin update dropped "server"; the owner can't see it, so an
		// edit mustn't keep sending it to validation.
		{name: "stored field the schema dropped", stored: map[string]any{"topic": "alerts", "server": "old"}, write: map[string]any{"priority": float64(1)},
			want: map[string]any{"topic": "alerts", "priority": float64(1)}},
		{name: "undeclared field", write: map[string]any{"server_url": "http://10.0.0.1"}, wantErr: true},
		{name: "clearing a plain field", stored: stored, clear: []string{"topic"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Merge(fields, Settings{Values: tc.stored}, tc.write, tc.clear)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Merge() = nil error, want one")
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got.Values, tc.want) {
				t.Fatalf("Merge() = %v, %v; want %v", got, err, tc.want)
			}
		})
	}

	// "api_key" was a secret before a plugin upgrade renamed it; the current
	// schema doesn't declare it, so it stays as hidden as it was.
	public, set := Settings{Values: map[string]any{"topic": "alerts", "token": "s3cret", "api_key": "old"}}.Public(fields)
	if !reflect.DeepEqual(public, map[string]any{"topic": "alerts"}) || !reflect.DeepEqual(set, []string{"token"}) {
		t.Fatalf("Public() = %v, %v; want only the declared public field, and the secret named", public, set)
	}
}

// A secret saved under one manifest stays write-only when a plugin upgrade
// keeps the key but drops its secret marking, until the owner replaces it.
func TestSavedSecretOutlivesItsMarking(t *testing.T) {
	v1 := Fields{Public: []string{"topic"}, Secret: []string{"token"}}
	v2 := Fields{Public: []string{"token", "topic"}}

	saved, err := Merge(v1, Settings{}, map[string]any{"topic": "alerts", "token": "s3cret"}, nil)
	if err != nil || !reflect.DeepEqual(saved.WriteOnly, []string{"token"}) {
		t.Fatalf("saved under v1 = %+v, %v; want token recorded as secret", saved, err)
	}
	raw, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}

	public, set := stored.Public(v2)
	if _, leaked := public["token"]; leaked || !reflect.DeepEqual(set, []string{"token"}) {
		t.Fatalf("under v2: settings %v, set %v; want the token kept write-only and shown as set", public, set)
	}
	if got := RedactText("bad token s3cret", &v2, stored); strings.Contains(got, "s3cret") {
		t.Fatalf("RedactText() = %q, leaks the saved secret", got)
	}
	// An editor that sends the field blank keeps it, still secret.
	kept, err := Merge(v2, stored, map[string]any{"token": "", "topic": "news"}, nil)
	if err != nil || kept.Values["token"] != "s3cret" || !reflect.DeepEqual(kept.WriteOnly, []string{"token"}) {
		t.Fatalf("blank edit under v2 = %+v, %v; want the secret kept and still secret", kept, err)
	}
	// Replacing it takes v2's classification.
	replaced, err := Merge(v2, kept, map[string]any{"token": "visible"}, nil)
	if err != nil || len(replaced.WriteOnly) != 0 {
		t.Fatalf("replaced under v2 = %+v, %v; want nothing secret", replaced, err)
	}

	// Settings stored without a write_only record don't say which values
	// were secret: under v2, which unmarked token, every value stays hidden.
	// A save records the value it replaced by v2 and keeps the rest hidden.
	for _, raw := range []string{
		`{"topic":"alerts","token":"s3cret"}`,
		`{"settings":{"topic":"alerts","token":"s3cret"}}`,
		`{"settings":{"topic":"alerts","token":"s3cret"},"secret_keys":["token"]}`,
	} {
		legacy, err := Decode([]byte(raw))
		if err != nil || legacy.Values["token"] != "s3cret" {
			t.Fatalf("decode %s = %+v, %v", raw, legacy, err)
		}
		public, set := legacy.Public(v2)
		if len(public) != 0 || !reflect.DeepEqual(set, []string{"token", "topic"}) {
			t.Fatalf("%s under v2: settings %v, set %v; want every value write-only", raw, public, set)
		}
		if got := RedactText("bad token s3cret", &v2, legacy); strings.Contains(got, "s3cret") {
			t.Fatalf("%s: RedactText() = %q, leaks the value", raw, got)
		}
		saved, err := Merge(v2, legacy, map[string]any{"topic": "news"}, nil)
		if err != nil || saved.unrecorded || saved.Values["token"] != "s3cret" || !reflect.DeepEqual(saved.WriteOnly, []string{"token"}) {
			t.Fatalf("%s: save under v2 = %+v, %v; want topic public and the untouched token still write-only", raw, saved, err)
		}
	}
}

func TestRedactText(t *testing.T) {
	fields := &Fields{Public: []string{"topic"}, Secret: []string{"token"}}
	stored := Settings{Values: map[string]any{"topic": "alerts", "token": "tk_live_123", "old_key": "legacy-key-9", "pin": float64(4321), "loud": true}}
	got := RedactText("token tk_live_123 rejected for alerts; legacy-key-9 expired; pin 4321; loud true; https://user:pw@example.com", fields, stored)
	for _, leaked := range []string{"tk_live_123", "legacy-key-9", "4321", "user:pw"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("RedactText() = %q, leaks %q", got, leaked)
		}
	}
	if !strings.Contains(got, "alerts") || !strings.Contains(got, "loud true") {
		t.Fatalf("RedactText() = %q, want public values kept", got)
	}

	// A provider can quote a credential encoded, stray space included, or
	// trimmed. A value too short for its encodings to be telling ("4321") is
	// masked only as written.
	secret := " tk_live_123/+? "
	var forms []string
	for _, value := range []string{secret, strings.TrimSpace(secret)} {
		forms = append(forms, value,
			base64.StdEncoding.EncodeToString([]byte(value)), base64.RawStdEncoding.EncodeToString([]byte(value)),
			base64.URLEncoding.EncodeToString([]byte(value)), base64.RawURLEncoding.EncodeToString([]byte(value)),
			url.QueryEscape(value), url.PathEscape(value), hex.EncodeToString([]byte(value)), strings.ToUpper(hex.EncodeToString([]byte(value))))
	}
	for _, encoded := range forms {
		withSecret := Settings{Values: map[string]any{"token": secret}, WriteOnly: []string{}}
		if got := RedactText("auth header "+encoded+" refused", fields, withSecret); strings.Contains(got, encoded) {
			t.Fatalf("RedactText() = %q, leaks the encoded secret %q", got, encoded)
		}
	}
	// The stored spelling can be long enough for its encodings to be masked
	// when the trimmed one isn't.
	padded := Settings{Values: map[string]any{"token": "tk_live "}, WriteOnly: []string{}}
	paddedEncoded := base64.StdEncoding.EncodeToString([]byte("tk_live "))
	if got := RedactText("auth header "+paddedEncoded+" refused", fields, padded); strings.Contains(got, paddedEncoded) {
		t.Fatalf("RedactText() = %q, leaks the encoding of a secret stored with a trailing space", got)
	}
	if got := RedactText("code NDMyMQ== at 34333231", fields, stored); !strings.Contains(got, "NDMyMQ==") || !strings.Contains(got, "34333231") {
		t.Fatalf("RedactText() = %q, masked encodings of a short value", got)
	}
}

// A schema can mark a field inside an object secret, which keeps the whole
// object back; every text inside it is masked.
func TestRedactTextMasksNestedSecrets(t *testing.T) {
	fields := &Fields{Public: []string{"topic"}, Secret: []string{"auth"}}
	stored := Settings{Values: map[string]any{"auth": map[string]any{"user": "board-bot", "keys": []any{"tk_nested_123"}}}}
	got := RedactText("login board-bot with tk_nested_123 refused", fields, stored)
	if strings.Contains(got, "board-bot") || strings.Contains(got, "tk_nested_123") {
		t.Fatalf("RedactText() = %q, leaks a nested secret", got)
	}
}

// A secret pasted as JSON, such as a service account key, has each of its
// values masked too, as a secret setting of its own would be.
func TestRedactTextMasksValuesInJSONSecrets(t *testing.T) {
	fields := &Fields{Secret: []string{"key"}}
	stored := Settings{Values: map[string]any{"key": `{"client_email":"bot@example.iam","private_key":"pk_abc123456789","project":7}`}}
	got := RedactText("refused pk_abc123456789 for bot@example.iam in project 7", fields, stored)
	for _, leaked := range []string{"pk_abc123456789", "bot@example.iam", "project 7"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("RedactText() = %q, leaks %q from the JSON secret", got, leaked)
		}
	}
}

// A long number inside a JSON secret is matched as written, and a secret
// holding a control character is matched once the text drops it.
func TestRedactTextMatchesSecretsAsTheTextShowsThem(t *testing.T) {
	fields := &Fields{Secret: []string{"key", "pin"}}
	stored := Settings{Values: map[string]any{"key": `{"pin":12345678901234567,"code":4.25e3}`, "pin": "ab\x01cd-secret"}}
	got := RedactText("refused 12345678901234567, code 4250 and ab\x01cd-secret", fields, stored)
	for _, leaked := range []string{"12345678901234567", "4250", "abcd-secret"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("RedactText() = %q, leaks %q", got, leaked)
		}
	}
}

// Masking runs in one pass: a short secret never matches inside a
// placeholder already put in, however often it repeats, and a value that
// only starts like JSON isn't read as JSON.
func TestRedactTextMasksInOnePass(t *testing.T) {
	fields := &Fields{Secret: []string{"list", "tail"}}
	repeated := `["rejected"` + strings.Repeat(`,"E"`, 30) + `]`
	stored := Settings{Values: map[string]any{"list": repeated, "tail": "[42]suffix"}}
	got := RedactText("rejected; HTTP 429", fields, stored)
	if got != logredact.Placeholder+"; HTTP 429" {
		t.Fatalf("RedactText() = %q, want the placeholder intact and the status code kept", got)
	}
	// Two secrets that overlap in the text are masked together.
	overlapping := Settings{Values: map[string]any{"list": "abcdef12", "tail": "ef123456"}}
	if got := RedactText("token abcdef123456 refused", fields, overlapping); got != "token "+logredact.Placeholder+" refused" {
		t.Fatalf("RedactText() = %q, want the overlapping secrets masked as one", got)
	}
}

// A link is kept whole or not at all: one that carries a secret, however
// short or encoded, is caught, and a long clean one is not.
func TestContainsSecret(t *testing.T) {
	fields := &Fields{Public: []string{"topic"}, Secret: []string{"token"}}
	stored := Settings{Values: map[string]any{"topic": "alerts", "token": "a/b"}}
	for _, link := range []string{"https://t.example/i/1?k=a/b", "https://t.example/i/1/a%2Fb", "https://t.example/i/1/a%2fb", "https://t.example/i/1/a%2fb?q=100%", "https://bot:pw@t.example/i/1"} {
		if !ContainsSecret(link, fields, stored) {
			t.Errorf("ContainsSecret(%q) = false, want true", link)
		}
	}
	long := "https://t.example/issues/alerts/" + strings.Repeat("x", 300)
	if ContainsSecret(long, fields, stored) {
		t.Errorf("ContainsSecret(long clean link) = true, want false")
	}
}

// Plugin text is stored as PostgreSQL text: a NUL byte or invalid UTF-8
// would fail the finalize and resend the message forever.
func TestRedactTextIsStorable(t *testing.T) {
	got := RedactText("bad\x00 gate\xff\xfeway\x1b[31m\nline two\t"+strings.Repeat("é", 400), nil)
	if strings.ContainsRune(got, 0) || !utf8.ValidString(got) || strings.ContainsRune(got, 0x1b) {
		t.Fatalf("RedactText() = %q, not storable", got)
	}
	if !strings.HasPrefix(got, "bad gateway[31m\nline two\t") || utf8.RuneCountInString(got) != MaxTextRunes {
		t.Fatalf("RedactText() = %q (%d runes), want control bytes dropped, newline and tab kept, %d runes",
			got, utf8.RuneCountInString(got), MaxTextRunes)
	}
}
