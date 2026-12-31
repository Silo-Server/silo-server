package profileavatar

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkurl"
)

const presetImageExt = ".png"

// PresetImages signs links to the bundled preset pictures and reads the
// picture a link names. Only signed-in callers are given a link; an <img> and
// the apps' image loaders send no credentials, so the link authorizes itself,
// as an uploaded avatar's does. A nil *PresetImages has no pictures.
type PresetImages struct {
	files  fs.FS
	signer *artworkurl.Signer
	// mu guards keys, populated lazily per preset ID so idle servers never
	// read and hash all bundled PNGs at startup.
	mu sync.RWMutex
	// keys maps a preset ID to its signed key, <id>.<revision>.png, or ""
	// when the picture is missing from files. The revision is a digest of the
	// picture, so replicas on different builds agree on a link exactly when
	// they hold the same bytes.
	keys map[string]string
}

// NewPresetImages returns a PresetImages backed by files, the built frontend.
// Picture digests are computed lazily on first use per preset ID; a preset
// whose picture is missing from the build gets no link.
func NewPresetImages(files fs.FS, signer *artworkurl.Signer) *PresetImages {
	if files == nil || signer == nil {
		return nil
	}
	return &PresetImages{files: files, signer: signer}
}

func presetFile(id string) string { return strings.TrimPrefix(PresetURL(id), "/") }

func (p *PresetImages) keyFor(id string) string {
	if !knownPreset(id) {
		return ""
	}
	p.mu.RLock()
	key, cached := p.keys[id]
	p.mu.RUnlock()
	if cached {
		return key
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if key, cached := p.keys[id]; cached {
		return key
	}

	var computed string
	if data, err := fs.ReadFile(p.files, presetFile(id)); err == nil {
		sum := sha256.Sum256(data)
		computed = id + "." + hex.EncodeToString(sum[:16]) + presetImageExt
	}
	if p.keys == nil {
		p.keys = make(map[string]string)
	}
	p.keys[id] = computed
	return computed
}

// URL returns a signed link to the picture of ref, a preset ID with or without
// PresetPrefix, or "" when this build has none.
func (p *PresetImages) URL(ref string) string {
	if p == nil {
		return ""
	}
	key := p.keyFor(strings.TrimPrefix(ref, PresetPrefix))
	if key == "" {
		return ""
	}
	url, _ := p.signer.Sign(key, time.Now())
	return url
}

// Open returns the picture a signed key names. It reports false for a bad or
// expired signature, and for a revision this build does not hold: another
// replica may serve those bytes, so these must not stand in for them.
func (p *PresetImages) Open(key string, exp int64, sig string, now time.Time) ([]byte, bool) {
	if p == nil || p.signer.Verify(key, exp, sig, now) != nil {
		return nil, false
	}
	id, _, _ := strings.Cut(key, ".")
	if expected := p.keyFor(id); expected == "" || expected != key {
		return nil, false
	}
	data, err := fs.ReadFile(p.files, presetFile(id))
	return data, err == nil
}
