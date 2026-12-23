package ai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/ai/llm"
)

// The model drops line 57 until it is asked for that line alone, twice. The job
// must still finish, with every cue in place and each batch published once.
func TestLLMTranslatorRecoversOmittedCue(t *testing.T) {
	var askedAlone atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Messages []llm.Message }
		var batch map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		user := req.Messages[1].Content
		_ = json.Unmarshal([]byte(user[strings.LastIndexByte(user, '\n')+1:]), &batch)
		for key, source := range batch {
			if source == "Line 57" && (len(batch) > 1 || askedAlone.Add(1) == 1) {
				delete(batch, key)
				continue
			}
			batch[key] = strings.Replace(source, "Line", "Ligne", 1)
		}
		content, _ := json.Marshal(batch)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": llm.Message{Role: "assistant", Content: string(content)}}},
		})
	}))
	defer server.Close()

	cues := make([]SubtitleCue, 100)
	want := make([]SubtitleCue, len(cues))
	for i := range cues {
		start := time.Duration(i) * time.Second
		cues[i] = SubtitleCue{Start: start, End: start + time.Second, Lines: []string{fmt.Sprintf("Line %d", i+1)}}
		want[i] = SubtitleCue{Start: start, End: start + time.Second, Lines: []string{fmt.Sprintf("Ligne %d", i+1)}}
	}
	var published []SubtitleCue
	var progress []int
	translator := NewLLMTranslator(llm.NewClient(llm.Config{BaseURL: server.URL, ChatModel: "test-model"}), 40, 2)
	got, err := translator.Translate(t.Context(), TranslateRequest{Cues: cues, SourceLanguage: "en", TargetLanguage: "fr"},
		func(batch []SubtitleCue, done, _ int) {
			published = append(published, batch...)
			progress = append(progress, done)
		})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(published, want) {
		t.Error("cues changed text, order or timing")
	}
	if !reflect.DeepEqual(progress, []int{40, 80, 100}) {
		t.Errorf("progress = %v", progress)
	}
}
