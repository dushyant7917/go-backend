package utils

import (
	"database/sql/driver"
	"encoding/json"
)

// MetadataKeyAppData is the users.metadata key holding the app's snapshot of the device (tracking flags, extinfo,
// madid, anon_id), sent to Meta with the user's events. It is always replaced as a whole, never merged: a field the
// app leaves out (an advertising ID the user has deleted) must not survive.
const MetadataKeyAppData = "app_data"

// Metadata is a custom type for JSONB fields
type Metadata map[string]interface{}

// Scan implements the sql.Scanner interface for Metadata
func (m *Metadata) Scan(value interface{}) error {
	if value == nil {
		*m = make(Metadata)
		return nil
	}
	bytes, ok := value.([]byte)
	if !ok {
		return nil
	}
	return json.Unmarshal(bytes, m)
}

// JSONValue is the driver.Value for a jsonb column: the JSON text as a string, never a []byte. Behind the transaction pooler
// the driver uses the simple protocol, which writes a []byte as bytea, and Postgres rejects that for a jsonb column. Every
// driver.Valuer of a jsonb column should return this.
func JSONValue(v any) (driver.Value, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

// Value implements the driver.Valuer interface for Metadata; a nil Metadata is stored as {}.
func (m Metadata) Value() (driver.Value, error) {
	if m == nil {
		m = make(Metadata)
	}
	return JSONValue(m)
}

// Int reads the whole number stored under key: 0 when the key is absent or holds something else. A number read back from the
// database is a float64, one set in memory is an int.
func (m Metadata) Int(key string) int {
	switch n := m[key].(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}
