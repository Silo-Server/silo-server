package ai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/ai/llm"
)

func TestLLMTranslatorRecoversOmittedCues(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 {
			t.Errorf("decode chat request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		user := req.Messages[1].Content
		var batch map[string]string
		if err := json.Unmarshal([]byte(user[strings.LastIndexByte(user, '\n')+1:]), &batch); err != nil {
			t.Errorf("decode cue batch: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		first := batch["1"]
		mu.Lock()
		requests = append(requests, fmt.Sprintf("%s (%d)", first, len(batch)))
		mu.Unlock()
		if first != "Line 1" {
			firstIndex, _ := strconv.Atoi(strings.TrimPrefix(first, "Line "))
			if !strings.Contains(user, fmt.Sprintf("\nLine %d\n\n", firstIndex-1)) {
				t.Errorf("batch starting at %s lacks preceding source cue", first)
			}
		}
		for key, source := range batch {
			batch[key] = strings.Replace(source, "Line", "Ligne", 1)
		}
		if len(batch) == 40 && (first == "Line 41" || first == "Line 121") {
			delete(batch, "17")
		}
		content, err := json.Marshal(batch)
		if err != nil {
			t.Errorf("encode chat content: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": llm.Message{Role: "assistant", Content: string(content)}}},
		})
	}))
	defer server.Close()

	const total = 160
	cues := make([]SubtitleCue, total)
	want := make([]SubtitleCue, total)
	for i := range cues {
		start := time.Duration(i) * time.Second
		cues[i] = SubtitleCue{Start: start, End: start + time.Second, Lines: []string{fmt.Sprintf("Line %d", i+1)}}
		want[i] = SubtitleCue{Start: start, End: start + time.Second, Lines: []string{fmt.Sprintf("Ligne %d", i+1)}}
	}
	translator := NewLLMTranslator(llm.NewClient(llm.Config{BaseURL: server.URL, ChatModel: "test-model"}), 40, 1)
	var progress []int
	got, err := translator.Translate(t.Context(), TranslateRequest{Cues: cues, SourceLanguage: "en", TargetLanguage: "fr"}, func(batch []SubtitleCue, done, count int) {
		progress = append(progress, done)
		if count != total || !reflect.DeepEqual(batch, want[done-len(batch):done]) {
			t.Errorf("unexpected batch at %d/%d", done, count)
		}
	})
	mu.Lock()
	defer mu.Unlock()
	if err != nil {
		t.Fatalf("translate: %v (published through cues %v)", err, progress)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("translated cues differ in text, order, or timing")
	}
	if !reflect.DeepEqual(progress, []int{40, 80, 120, 160}) {
		t.Errorf("progress = %v", progress)
	}
	wantRequests := []string{
		"Line 1 (40)",
		"Line 41 (40)", "Line 41 (40)", "Line 41 (40)", "Line 41 (20)", "Line 61 (20)",
		"Line 81 (40)",
		"Line 121 (40)", "Line 121 (40)", "Line 121 (40)", "Line 121 (20)", "Line 141 (20)",
	}
	if !reflect.DeepEqual(requests, wantRequests) {
		t.Errorf("requests = %v, want %v", requests, wantRequests)
	}
	t.Logf("translated %d cues in order with their original timing; published through cues %v", len(got), progress)
}
