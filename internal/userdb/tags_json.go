package userdb

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
)

// tagsJSON stores a tag list in a TEXT column as a JSON array: it binds
// *tags as one, never null, and scans one back into *tags (nil for an empty
// array).
type tagsJSON struct{ tags *[]string }

func (t tagsJSON) Value() (driver.Value, error) {
	if t.tags == nil || len(*t.tags) == 0 {
		return "[]", nil
	}
	b, _ := json.Marshal(*t.tags) // a []string always marshals
	return string(b), nil
}

func (t tagsJSON) Scan(src any) error {
	var raw []byte
	switch v := src.(type) {
	case nil:
		*t.tags = nil
		return nil
	case string:
		raw = []byte(v)
	case []byte:
		raw = v
	default:
		return fmt.Errorf("scanning tags: unsupported type %T", src)
	}
	var tags []string
	if err := json.Unmarshal(raw, &tags); err != nil {
		return fmt.Errorf("scanning tags: %w", err)
	}
	if len(tags) == 0 {
		tags = nil
	}
	*t.tags = tags
	return nil
}
