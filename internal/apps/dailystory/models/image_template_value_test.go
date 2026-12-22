package models

import "testing"

// Value must return a string, not []byte: see utils.JSONValue.
func TestTemplateConfigValueIsAJSONString(t *testing.T) {
	v, err := TemplateConfig{Name: &TextConfig{}}.Value()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := v.(string); !ok {
		t.Fatalf("Value() is %T, want string", v)
	}
}
