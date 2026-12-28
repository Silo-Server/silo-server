package companion

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/models"
)

// promptVersion names the prompts and limits a stored result was written
// under. It is a hash of them, so editing a prompt rule or a limit makes every
// stored result stale on its next request, with no number to remember to bump.
var promptVersion = hashParts(
	digestSystem, soFarSystem, combineSystem,
	strconv.Itoa(digestInputChars), strconv.Itoa(soFarInputChars), strconv.Itoa(itemMaxChars),
	strconv.Itoa(digestMaxEvents), strconv.Itoa(soFarMaxEvents), strconv.Itoa(recapMaxBullets),
	strconv.Itoa(previouslyEpisodes), strconv.Itoa(lastSeasonEpisodes), strconv.Itoa(synopsisMaxChars),
)

func hashParts(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "%d:%s;", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// fingerprintEnv is what a fingerprint depends on besides the plan: the
// version of the prompts and of the stored transcript layout.
type fingerprintEnv struct {
	prompt  string
	payload int
}

var liveEnv = fingerprintEnv{prompt: promptVersion, payload: dialogue.PayloadVersion}

type sourceDoc struct {
	File int `json:"file"`
	// Identity is the media file a transcript was read from. A file replaced
	// in place can keep the modification time and track that Source names.
	Identity *dialogue.Identity `json:"identity,omitempty"`
	Source   *dialogue.Source   `json:"source,omitempty"`
	Cuts     [][2]int64         `json:"cuts,omitempty"`
	Synopsis string             `json:"synopsis,omitempty"`
	// Listing is the hash of what a digest reads of Source.Listing.
	Listing string `json:"listing,omitempty"`
}

type fingerprintDoc struct {
	Prompt  string      `json:"prompt"`
	Payload int         `json:"payload"`
	Kind    string      `json:"kind"`
	Sources []sourceDoc `json:"sources"`
}

// Fingerprint hashes what a recap of the plan is written from: each source's
// file identity and transcript descriptor (descriptors, by file ID, for every source that is not
// SynopsisOnly), the transcript layout version, every cut span, every synopsis
// and the prompt version. The model is not part of it, and a "So far"
// fingerprint leaves out the point, so every point of one file shares it.
func (p RecapPlan) Fingerprint(descriptors map[int]dialogue.Source) (string, error) {
	return p.fingerprint(liveEnv, descriptors)
}

func (p RecapPlan) fingerprint(env fingerprintEnv, descriptors map[int]dialogue.Source) (string, error) {
	doc := fingerprintDoc{}
	doc.Prompt = env.prompt
	doc.Payload = env.payload
	doc.Kind = string(p.kind)
	for _, s := range p.sources {
		sd := sourceDoc{File: s.File.ID, Synopsis: s.Synopsis, Listing: listingKey(s.Listing)}
		for _, c := range s.Cuts {
			sd.Cuts = append(sd.Cuts, [2]int64{c.Start.Milliseconds(), c.End.Milliseconds()})
		}
		if !s.SynopsisOnly {
			d, ok := descriptors[s.File.ID]
			if !ok {
				return "", fmt.Errorf("fingerprint: no transcript descriptor for file %d", s.File.ID)
			}
			ident := dialogue.IdentityOf(s.File)
			sd.Source, sd.Identity = &d, &ident
		}
		doc.Sources = append(doc.Sources, sd)
	}
	return hashDoc(doc), nil
}

// DigestFingerprint hashes what the digest of one file of the plan is written
// from: the file's identity and transcript descriptor, the layout version, the file's cut
// spans, its listing and the prompt version.
func (p RecapPlan) DigestFingerprint(fileID int, descriptor dialogue.Source) (string, error) {
	src, ok := p.source(fileID)
	if !ok || src.SynopsisOnly {
		return "", fmt.Errorf("fingerprint: file %d is not a text source of the plan", fileID)
	}
	return digestFingerprint(src.File, src.Cuts, listingKey(src.Listing), descriptor), nil
}

// listingKey is the hash of a listing, "" for none. A reader of digests keeps
// the hash, so the listing itself cannot reach its prompt.
func listingKey(listing []listed) string {
	if len(listing) == 0 {
		return ""
	}
	parts := make([]string, 0, 2*len(listing))
	for _, l := range listing {
		parts = append(parts, l.label, l.synopsis)
	}
	return hashParts(parts...)
}

// digestFingerprint is DigestFingerprint of a file with the cut spans cuts and
// a listing of key listing, for a reader that holds no recap plan.
func digestFingerprint(file *models.MediaFile, cuts []Span, listing string, descriptor dialogue.Source) string {
	doc := fingerprintDoc{Prompt: liveEnv.prompt, Payload: liveEnv.payload, Kind: "digest"}
	ident := dialogue.IdentityOf(file)
	sd := sourceDoc{File: file.ID, Identity: &ident, Source: &descriptor, Listing: listing}
	for _, c := range cuts {
		sd.Cuts = append(sd.Cuts, [2]int64{c.Start.Milliseconds(), c.End.Milliseconds()})
	}
	doc.Sources = []sourceDoc{sd}
	return hashDoc(doc)
}

func hashDoc(doc fingerprintDoc) string {
	raw, _ := json.Marshal(doc) // a document of strings, numbers and a transcript descriptor always encodes
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
