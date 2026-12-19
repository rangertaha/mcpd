package store

import (
	"database/sql/driver"
	"fmt"
)

// JSON is a JSON document stored as TEXT, so SQL can search it (SQLite
// does not LIKE-match BLOBs) and PostgreSQL can cast it to jsonb.
type JSON string

// MarshalJSON writes the document as is; empty is null.
func (j JSON) MarshalJSON() ([]byte, error) {
	if j == "" {
		return []byte("null"), nil
	}
	return []byte(j), nil
}

// UnmarshalJSON keeps the raw document.
func (j *JSON) UnmarshalJSON(b []byte) error {
	*j = JSON(b)
	return nil
}

// Value stores the document as text.
func (j JSON) Value() (driver.Value, error) {
	if j == "" {
		return "null", nil
	}
	return string(j), nil
}

// Scan reads text or bytes.
func (j *JSON) Scan(v any) error {
	switch x := v.(type) {
	case string:
		*j = JSON(x)
	case []byte:
		*j = JSON(x)
	case nil:
		*j = "null"
	default:
		return fmt.Errorf("store.JSON: cannot scan %T", v)
	}
	return nil
}
