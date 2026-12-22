package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
)

// LibraryChoiceKey is the reserved section config key holding a row's
// LibraryChoice.
const LibraryChoiceKey = "library_choice"

// The modes of a LibraryChoice.
const (
	LibraryChoiceAll    = "all"
	LibraryChoiceExcept = "except"
	LibraryChoiceOnly   = "only"
)

// maxLibraryChoiceIDs bounds the libraries one choice names.
const maxLibraryChoiceIDs = 512

// LibraryChoice is which libraries a Home row of titles shows: every library,
// every one but LibraryIDs, or only LibraryIDs. A config that holds one has
// its whole library choice there: the config's older include keys
// (filter_library_id, filter_library_ids, and library_ids of a query
// definition) are then ignored.
type LibraryChoice struct {
	Mode       string `json:"mode"`
	LibraryIDs []int  `json:"library_ids,omitempty"`
}

// ParseLibraryChoice reads the library choice of a section config that is about
// to be saved, or nil when the config holds none. The error describes a choice
// no row may be saved with.
func ParseLibraryChoice(config json.RawMessage) (*LibraryChoice, error) {
	return parseLibraryChoice(config, false)
}

// ReadLibraryChoice is the library choice of a stored section config, or nil
// when the config holds none it can use. It ignores members it does not know,
// so a choice a later version extends still leaves the same libraries out.
func ReadLibraryChoice(config json.RawMessage) *LibraryChoice {
	choice, _ := parseLibraryChoice(config, true)
	return choice
}

func parseLibraryChoice(config json.RawMessage, allowUnknown bool) (*LibraryChoice, error) {
	// Most configs hold no choice, and this runs for every row of every read.
	if !bytes.Contains(config, []byte(LibraryChoiceKey)) {
		return nil, nil //nolint:nilnil // a config without a choice is not an error
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(config, &doc) != nil {
		return nil, nil //nolint:nilnil,nilerr // the config's own parser reports it
	}
	raw, ok := doc[LibraryChoiceKey]
	if !ok {
		return nil, nil //nolint:nilnil // the key's text was inside a value
	}
	choice := decodeLibraryChoice(raw, allowUnknown)
	if choice == nil {
		return nil, errors.New("library_choice must be an object with only mode and a library_ids array")
	}
	switch choice.Mode {
	case LibraryChoiceAll:
		if len(choice.LibraryIDs) > 0 {
			return nil, errors.New("library_choice.library_ids must be empty when mode is all")
		}
	case LibraryChoiceExcept, LibraryChoiceOnly:
		if len(choice.LibraryIDs) == 0 {
			return nil, fmt.Errorf("library_choice.library_ids must name a library when mode is %s", choice.Mode)
		}
	default:
		return nil, errors.New("library_choice.mode must be all, except, or only")
	}
	if len(choice.LibraryIDs) > maxLibraryChoiceIDs {
		return nil, fmt.Errorf("library_choice.library_ids must name at most %d libraries", maxLibraryChoiceIDs)
	}
	seen := make(map[int]struct{}, len(choice.LibraryIDs))
	for _, id := range choice.LibraryIDs {
		if _, dup := seen[id]; dup || id <= 0 || id > math.MaxInt32 {
			return nil, errors.New("library_choice.library_ids must be unique positive library IDs")
		}
		seen[id] = struct{}{}
	}
	return choice, nil
}

// decodeLibraryChoice decodes a choice by its exact member names, which other
// readers of the config look up, or answers nil. encoding/json would also take
// "MODE", or null for the array.
func decodeLibraryChoice(raw json.RawMessage, allowUnknown bool) *LibraryChoice {
	var members map[string]json.RawMessage
	if json.Unmarshal(raw, &members) != nil || members == nil {
		return nil
	}
	choice := &LibraryChoice{}
	for name, value := range members {
		var err error
		switch name {
		case "mode":
			err = json.Unmarshal(value, &choice.Mode)
		case "library_ids":
			if err = json.Unmarshal(value, &choice.LibraryIDs); choice.LibraryIDs == nil {
				return nil
			}
		default:
			if !allowUnknown {
				return nil
			}
		}
		if err != nil {
			return nil
		}
	}
	return choice
}

// included is the choice as an include list: the libraries of an "only"
// choice, and nil for the others, which name none to include.
func (c *LibraryChoice) included() []int {
	if c.Mode != LibraryChoiceOnly {
		return nil
	}
	return slices.Clone(c.LibraryIDs)
}
