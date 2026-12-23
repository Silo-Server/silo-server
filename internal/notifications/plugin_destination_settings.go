package notifications

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"

	publicconfig "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/config"
	publicmanifest "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
)

// pluginSettingInvalid is the API field error code for a value that fails a
// rule with no more specific code.
const pluginSettingInvalid = "invalid"

// checkPluginSettings checks merged settings against the channel's JSON
// Schema with the SDK's config validator, the one plugin configuration uses.
// A destination schema is flat (manifest.ValidateDestinationSchema), so this
// covers declared scalar types, required fields, enum, string length and
// pattern, and numeric bounds; anything more is the plugin's
// ValidateDestination. mergePluginSettings has already refused undeclared
// fields, and a stored secret left blank is in merged, so it counts as
// present. An integer beyond maxSafePluginInteger is refused too.
func checkPluginSettings(channel PluginChannel, merged map[string]any) error {
	var fields []PluginSettingError
	if err := publicconfig.ValidateValue(channel.Schema, "destination", channel.CapabilityID, merged); err != nil {
		var invalid *jsonschema.ValidationError
		if !errors.As(err, &invalid) {
			// The schema itself doesn't compile. Install refuses such a form
			// and the channel listing skips a stored one, so waiting won't
			// fix it: the channel counts as not provided.
			return fmt.Errorf("%w: %w: %w", ErrPluginChannelUnavailable, ErrPluginChannelNotProvided, err)
		}
		collectPluginSettingErrors(invalid, &fields)
		if len(fields) == 0 {
			fields = append(fields, PluginSettingError{Code: pluginSettingInvalid, Message: "The settings don't fit this destination's form."})
		}
	}
	// An integer too large to carry is out of range whatever else the schema
	// says about it, such as not being one of a select's options.
	for _, key := range unsafePluginIntegers(channel, merged) {
		fields = slices.DeleteFunc(fields, func(f PluginSettingError) bool { return f.Field == key })
		fields = append(fields, PluginSettingError{Field: key, Code: "out_of_range", Message: "Out of the allowed range."})
	}
	if len(fields) == 0 {
		return nil
	}
	slices.SortFunc(fields, func(a, b PluginSettingError) int { return cmp.Compare(a.Field, b.Field) })
	return &PluginDestinationSettingsError{Fields: fields}
}

// maxSafePluginInteger is the largest integer a JSON or protobuf number
// carries exactly, 2^53-1. Settings reach a plugin as a protobuf Struct,
// whose numbers are doubles, so a larger integer would arrive rounded. It is
// the SDK's bound for manifest options and defaults.
const maxSafePluginInteger = publicmanifest.MaxSafeInteger

// unsafePluginIntegers returns the keys of integer fields whose value is
// beyond maxSafePluginInteger in magnitude.
func unsafePluginIntegers(channel PluginChannel, values map[string]any) []string {
	var schema struct {
		Properties map[string]pluginSchemaProperty `json:"properties"`
	}
	if json.Unmarshal([]byte(channel.Schema.GetJsonSchema()), &schema) != nil {
		return nil
	}
	var out []string
	for key, value := range values {
		var valueType string
		if json.Unmarshal(schema.Properties[key].Type, &valueType) != nil || valueType != "integer" {
			continue
		}
		var unsafe bool
		switch v := value.(type) {
		case float64:
			unsafe = v > maxSafePluginInteger || v < -maxSafePluginInteger
		case int64:
			unsafe = v > maxSafePluginInteger || v < -maxSafePluginInteger
		case json.Number:
			f, err := v.Float64()
			unsafe = err == nil && (f > maxSafePluginInteger || f < -maxSafePluginInteger)
		}
		if unsafe {
			out = append(out, key)
		}
	}
	return out
}

// collectPluginSettingErrors flattens a validation error into one entry per
// failing field. Only leaves name a failure; their parents group them.
func collectPluginSettingErrors(e *jsonschema.ValidationError, out *[]PluginSettingError) {
	if len(e.Causes) > 0 {
		for _, cause := range e.Causes {
			collectPluginSettingErrors(cause, out)
		}
		return
	}
	field := strings.Join(e.InstanceLocation, ".")
	switch k := e.ErrorKind.(type) {
	case *kind.Required:
		for _, missing := range k.Missing {
			*out = append(*out, PluginSettingError{Field: missing, Code: "required", Message: "This setting is required."})
		}
	case *kind.Type:
		*out = append(*out, PluginSettingError{Field: field, Code: "invalid_type", Message: "Expected a " + strings.Join(k.Want, " or ") + "."})
	case *kind.Enum:
		*out = append(*out, PluginSettingError{Field: field, Code: "invalid_enum", Message: "Not one of the allowed values."})
	case *kind.MinLength, *kind.MaxLength, *kind.Minimum, *kind.Maximum, *kind.ExclusiveMinimum, *kind.ExclusiveMaximum:
		*out = append(*out, PluginSettingError{Field: field, Code: "out_of_range", Message: "Out of the allowed range."})
	case *kind.Pattern:
		*out = append(*out, PluginSettingError{Field: field, Code: pluginSettingInvalid, Message: "Not in the expected format."})
	case *kind.AdditionalProperties:
		for _, extra := range k.Properties {
			*out = append(*out, PluginSettingError{Field: extra, Code: "unknown_field", Message: "Not a setting of this destination."})
		}
	default:
		*out = append(*out, PluginSettingError{Field: field, Code: pluginSettingInvalid, Message: "Not a valid value."})
	}
}
