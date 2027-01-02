package catalog

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
)

// searchDigestBytes is how many bytes of a SHA-256 a document's digests keep:
// 128 bits, enough that two different documents do not collide.
const searchDigestBytes = 16

// setCatalogSearchDocumentDigests fingerprints each document after its vector
// is attached, so every document Silo writes to the index carries both digests.
func setCatalogSearchDocumentDigests(docs []catalogSearchDocument) error {
	for idx := range docs {
		digest, err := catalogSearchDocDigest(docs[idx])
		if err != nil {
			return fmt.Errorf("digest catalog search document %q: %w", docs[idx].ContentID, err)
		}
		docs[idx].DocDigest = digest
		docs[idx].VectorDigest = catalogSearchVectorDigest(docs[idx].Vectors)
	}
	return nil
}

// catalogSearchDocDigest hashes the document's JSON encoding without `_vectors`
// and without the two digest fields. It hashes the encoding Silo sends, so it
// covers every field by construction and no field list can fall out of step.
// The one field it cannot see is one tagged `json:"-"`; today that is Aliases,
// which feeds TitleVariants and so is covered through it.
func catalogSearchDocDigest(doc catalogSearchDocument) (string, error) {
	doc.Vectors = nil
	doc.DocDigest = ""
	doc.VectorDigest = ""
	data, err := json.Marshal(&doc)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:searchDigestBytes]), nil
}

// catalogSearchVectorDigest hashes the embedder name and the float32 bytes of
// the vector Silo sends. An explicit null and an absent `_vectors` (semantic
// search off) each hash to a value of their own.
func catalogSearchVectorDigest(vectors map[string][]float32) string {
	hash := sha256.New()
	write := func(data []byte) { _, _ = hash.Write(data) } // hash.Hash.Write never fails
	if vectors == nil {
		write([]byte("vectors:absent"))
	} else {
		names := make([]string, 0, len(vectors))
		for name := range vectors {
			names = append(names, name)
		}
		slices.Sort(names)
		var word [4]byte
		for _, name := range names {
			write([]byte(name))
			write([]byte{0})
			vector := vectors[name]
			if len(vector) == 0 {
				write([]byte("null"))
				continue
			}
			write([]byte("vector"))
			for _, value := range vector {
				binary.LittleEndian.PutUint32(word[:], math.Float32bits(value))
				write(word[:])
			}
		}
	}
	return hex.EncodeToString(hash.Sum(nil)[:searchDigestBytes])
}

// searchWritePlan is what one round sends to the active index.
type searchWritePlan struct {
	// upserts are posted whole. A document whose vector the index already holds
	// has Vectors cleared, so it is posted without `_vectors`.
	upserts []catalogSearchDocument
	deletes []string
	// unchanged counts the titles that need no write; vectorsOmitted counts the
	// non-empty vectors left out of a post.
	unchanged      int
	vectorsOmitted int
}

// titles returns every title the plan writes or deletes.
func (p searchWritePlan) titles() []string {
	titles := make([]string, 0, len(p.upserts)+len(p.deletes))
	for _, doc := range p.upserts {
		titles = append(titles, doc.ContentID)
	}
	return append(titles, p.deletes...)
}

// planCatalogSearchWrites sorts each title into a post, a post without its
// vector, a delete, or nothing. docs are the titles' documents from PostgreSQL;
// a title without one is deleted. pinned titles have a Silo write that may not
// have finished, so they are written as today and never skipped. indexed holds
// the digests the index returned for the unpinned titles; indexedKnown is false
// when the fetch was unavailable, which writes every title as today.
//
//	PostgreSQL     index                                       write
//	document       pinned, or fetch unavailable                post whole
//	document       absent, or a digest missing                 post whole
//	document       both digests equal                          none
//	document       vector digest equal, document differs,
//	               vector non-empty                            post without _vectors
//	document       vector digest equal, document differs,
//	               vector null or semantic search off          post whole
//	document       vector digest differs                       post whole
//	no document    pinned, or fetch unavailable                delete
//	no document    absent                                      none
//	no document    present                                     delete
func planCatalogSearchWrites(titles []string, docs []catalogSearchDocument, pinned map[string]struct{}, indexed map[string]meilisearchDocumentDigests, indexedKnown bool) searchWritePlan {
	byID := make(map[string]*catalogSearchDocument, len(docs))
	for idx := range docs {
		byID[docs[idx].ContentID] = &docs[idx]
	}
	var plan searchWritePlan
	for _, title := range titles {
		_, isPinned := pinned[title]
		known := indexedKnown && !isPinned
		stored, present := indexed[title]
		doc, hasDoc := byID[title]
		if !hasDoc {
			if !known || present {
				plan.deletes = append(plan.deletes, title)
			} else {
				plan.unchanged++
			}
			continue
		}
		switch {
		case !known, !present, stored.DocDigest == "", stored.VectorDigest == "", stored.VectorDigest != doc.VectorDigest:
			plan.upserts = append(plan.upserts, *doc)
		case stored.DocDigest == doc.DocDigest:
			plan.unchanged++
		case catalogSearchDocumentHasVector(*doc):
			withoutVector := *doc
			withoutVector.Vectors = nil
			plan.upserts = append(plan.upserts, withoutVector)
			plan.vectorsOmitted++
		default:
			plan.upserts = append(plan.upserts, *doc)
		}
	}
	return plan
}
