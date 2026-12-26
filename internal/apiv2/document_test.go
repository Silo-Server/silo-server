package apiv2

import (
	"encoding/json"
	"sync"
	"testing"
)

// The generator has no runtime dependencies. Cache immutable JSON while each
// consumer receives its own bytes and decoded schema objects.
var generatedOpenAPI = sync.OnceValues(func() (string, error) {
	raw, err := GenerateOpenAPI()
	return string(raw), err
})

func generatedOpenAPIBytes() ([]byte, error) {
	raw, err := generatedOpenAPI()
	return []byte(raw), err
}

// generatedDocument decodes the generator's output for the tests that walk it.
func generatedDocument(t *testing.T) map[string]any {
	t.Helper()
	raw, err := generatedOpenAPIBytes()
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}
