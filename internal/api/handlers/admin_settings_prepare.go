package handlers

import (
	"context"
	"net/http"
	"sort"
	"strings"

	"github.com/Silo-Server/silo-server/internal/ai/chatgpt"
	"github.com/Silo-Server/silo-server/internal/config"
)

// codeBadRequest is the API error code of a setting the write refuses as
// given.
const codeBadRequest = "bad_request"

// preparedAdminSettings is a settings batch checked before its write takes
// the settings lock: its keys in order, its normalized values, the Redis
// connection it moves the next start to, and the ChatGPT models it may pick.
type preparedAdminSettings struct {
	keys            []string
	normalized      map[string]string
	checkedRedis    config.RedisConfig
	modelValidation *chatgpt.ModelValidation
	// restored marks values a backup restore brings back. They were accepted
	// once, so limits that only new choices have to meet don't apply.
	restored bool
}

// prepareAdminSettings checks and normalizes values without a transaction:
// it reads the stored settings through the pool (checkRedisSave, the ChatGPT
// selection) and probes Redis, ChatGPT and diagnostics storage. A write that
// holds a transaction runs it first, so the write never waits for a second
// connection while it holds one; applyAdminSettings confirms under the
// settings lock what could have moved since.
func (h *AdminHandler) prepareAdminSettings(ctx context.Context, values map[string]string) (preparedAdminSettings, error) {
	if err := h.settingsLeadingChecks(values); err != nil {
		return preparedAdminSettings{}, err
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		if strings.TrimSpace(key) == "" {
			return preparedAdminSettings{}, &APIError{Status: http.StatusBadRequest, Code: codeBadRequest, Message: "Setting key is required"}
		}
		if machineManagedSettingKeys[key] {
			return preparedAdminSettings{}, &APIError{Status: http.StatusBadRequest, Code: codeBadRequest, Message: key + " is managed internally"}
		}
		if h.environmentRefusesSave(key, values[key]) {
			return preparedAdminSettings{}, &APIError{Status: http.StatusBadRequest, Code: "managed_by_environment", Message: key + " is managed by an environment variable"}
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)

	normalized := make(map[string]string, len(values))
	for _, key := range keys {
		value, code, err := h.normalizeBatchSetting(ctx, key, values[key])
		if err != nil {
			return preparedAdminSettings{}, &APIError{Status: http.StatusBadRequest, Code: code, Message: err.Error()}
		}
		if key == artworkLocalPathKey {
			if err := checkArtworkLocalPath(value, "values."+key); err != nil {
				return preparedAdminSettings{}, err
			}
		}
		normalized[key] = value
	}
	checkedRedis, err := h.checkRedisSave(ctx, normalized)
	if err != nil {
		return preparedAdminSettings{}, err
	}
	modelValidation, err := h.prepareAIModelValidation(ctx, normalized)
	if err != nil {
		return preparedAdminSettings{}, err
	}
	return preparedAdminSettings{keys: keys, normalized: normalized, checkedRedis: checkedRedis, modelValidation: modelValidation}, nil
}
