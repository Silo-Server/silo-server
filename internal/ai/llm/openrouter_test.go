package llm

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestTranscribeRejectsUnusableSegmentsWithoutRetry(t *testing.T) {
	for name, body := range map[string]string{
		"missing segments":        `{"text":"Hello"}`,
		"null segments":           `{"text":"Hello","segments":null}`,
		"text with empty entries": `{"text":"Hello","segments":[{"start":0,"end":0,"text":""}]}`,
		"text without segments":   `{"text":"Hello","segments":[]}`,
		"missing start":           `{"segments":[{"end":1,"text":"Hello"}]}`,
		"missing end":             `{"segments":[{"start":0,"text":"Hello"}]}`,
		"null start":              `{"segments":[{"start":null,"end":1,"text":"Hello"}]}`,
		"negative start":          `{"segments":[{"start":-1,"end":1,"text":"Hello"}]}`,
		"reversed":                `{"segments":[{"start":2,"end":1,"text":"Hello"}]}`,
		"zero duration":           `{"segments":[{"start":0,"end":0,"text":"Hello"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			client := NewClient(Config{ASRBaseURL: "https://openrouter.ai/api/v1", ASRModel: "openai/whisper-large-v3"})
			calls := 0
			client.asrHTTP.Transport = retryRoundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			_, err := client.Transcribe(t.Context(), TranscribeRequest{Filename: "test.wav", Audio: []byte("x")})
			if err == nil || calls != 1 {
				t.Fatalf("error = %v, calls = %d; want rejection without retries", err, calls)
			}
			if (name == "missing segments" || name == "null segments") && !strings.Contains(err.Error(), "verbose_json") {
				t.Fatalf("missing segments error = %v, want verbose_json configuration hint", err)
			}
		})
	}
}

func TestTranscribeNormalizesWordTimingStyles(t *testing.T) {
	for _, test := range []struct {
		name string
		body string
		want []TranscriptionWord
	}{
		{
			name: "whisper.cpp tokens",
			body: `{"segments":[{"start":0.1,"end":1.2,"text":"Waldimar, it's here.","words":[
				{"word":" Wal","start":0.1,"end":0.3},
				{"word":"dim","start":0.3,"end":0.5},
				{"word":"ar","start":0.5,"end":0.6},
				{"word":",","start":0.6,"end":0.6},
				{"word":" it","start":0.7,"end":0.8},
				{"word":"'s","start":0.8,"end":0.9},
				{"word":" here","start":0.9,"end":1.1},
				{"word":".","start":1.1,"end":1.2}
			]}]}`,
			want: []TranscriptionWord{
				{Start: 0.1, End: 0.6, Text: "Waldimar,"},
				{Start: 0.7, End: 0.9, Text: "it's"},
				{Start: 0.9, End: 1.2, Text: "here."},
			},
		},
		{
			name: "top-level tokens with a separate space",
			body: `{"segments":[{"start":0,"end":1,"text":"Hi there!"}],"words":[
				{"word":"\u00a0Hi","start":0,"end":0.3},
				{"word":" ","start":0.3,"end":0.4},
				{"word":"there","start":0.4,"end":0.9},
				{"word":"!","start":0.9,"end":1}
			]}`,
			want: []TranscriptionWord{
				{Start: 0, End: 0.3, Text: "Hi"},
				{Start: 0.4, End: 1, Text: "there!"},
			},
		},
		{
			name: "whole words",
			body: `{"segments":[{"start":0,"end":1,"text":"Hello world.","words":[
				{"word":"Hello","start":0,"end":0.4},
				{"word":"world.","start":0.5,"end":1}
			]}]}`,
			want: []TranscriptionWord{
				{Start: 0, End: 0.4, Text: "Hello"},
				{Start: 0.5, End: 1, Text: "world."},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := NewClient(Config{ASRBaseURL: "https://asr.example.test", ASRModel: "whisper-1"})
			client.asrHTTP.Transport = retryRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return okResponse(test.body), nil
			})

			got, err := client.Transcribe(t.Context(), TranscribeRequest{Filename: "test.wav", Audio: []byte("x")})
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Segments) != 1 {
				t.Fatalf("segments = %d, want 1", len(got.Segments))
			}
			if words := got.Segments[0].Words; !slices.Equal(words, test.want) {
				t.Errorf("words = %+v, want %+v", words, test.want)
			}
		})
	}
}
