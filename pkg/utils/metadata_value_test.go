package utils

import "testing"

func TestJSONValueIsAString(t *testing.T) {
	v, err := JSONValue(map[string]int{"a": 1})
	if err != nil || v != `{"a":1}` {
		t.Fatalf("got %#v, %v, want the JSON text as a string", v, err)
	}
}

// Value must return a string, not []byte: see JSONValue.
func TestMetadataValueIsAJSONString(t *testing.T) {
	for name, m := range map[string]Metadata{"nil": nil, "empty": {}, "filled": {"a": 1, "nested": map[string]any{"k": "v"}}} {
		v, err := m.Value()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, ok := v.(string); !ok {
			t.Fatalf("%s: Value() is %T, want string", name, v)
		}
	}
	if v, _ := Metadata(nil).Value(); v != "{}" {
		t.Fatalf("nil Metadata stored as %q, want {}", v)
	}
}
