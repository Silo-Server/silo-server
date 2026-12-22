package api

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/ebookconvert"
)

type kindleFlag string

func (f kindleFlag) Get(context.Context, string) (string, error)     { return string(f), nil }
func (kindleFlag) Set(context.Context, string, string) error         { return nil }
func (kindleFlag) GetAll(context.Context) (map[string]string, error) { return nil, nil }

// TestEbookConversionStartsWhenEnabled: the converter is built on the first
// use after the flag is on, and a server with it off builds nothing.
func TestEbookConversionStartsWhenEnabled(t *testing.T) {
	built := func(dir string) bool {
		entries, err := os.ReadDir(dir)
		return err == nil && len(entries) > 0
	}
	source, err := filepath.Abs("../ebookconvert/testdata/sample-ncx.mobi")
	if err != nil {
		t.Fatal(err)
	}
	for _, flag := range []kindleFlag{"false", "true"} {
		dir := t.TempDir()
		cfg := &config.Config{}
		cfg.Playback.TranscodeDir = filepath.Join(dir, "transcode")
		conversion := buildEbookConversion(Dependencies{Config: cfg}, flag)
		if on := conversion.Enabled(t.Context()); on != (flag == "true") {
			t.Fatalf("flag %s: enabled = %v", flag, on)
		}
		if flag == "false" {
			if built(dir) {
				t.Fatal("the converter was built with the flag off")
			}
			continue
		}
		key, err := ebookconvert.SourceKeyFromStat(1, source)
		if err != nil {
			t.Fatal(err)
		}
		epub, err := conversion.Converter.GetOrConvert(t.Context(), source, key)
		if err != nil {
			t.Fatal(err)
		}
		_ = epub.Close()
	}
}
