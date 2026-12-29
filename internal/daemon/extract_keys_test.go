package daemon

import (
	"reflect"
	"testing"
)

func TestExtractKeysHandlesStringsAndArrays(t *testing.T) {
	cases := []struct {
		name string
		body map[string]any
		want []string
	}{
		{
			name: "single_key_string",
			body: map[string]any{"keys": "Enter"},
			want: []string{"Enter"},
		},
		{
			name: "multi_key_space_separated_string",
			body: map[string]any{"keys": "Down Down Enter"},
			want: []string{"Down", "Down", "Enter"},
		},
		{
			name: "legacy_key_field",
			body: map[string]any{"key": "Escape"},
			want: []string{"Escape"},
		},
		{
			name: "json_array_of_keys",
			body: map[string]any{"keys": []any{"Up", "Enter"}},
			want: []string{"Up", "Enter"},
		},
		{
			name: "string_slice_of_keys",
			body: map[string]any{"keys": []string{"1"}},
			want: []string{"1"},
		},
		{
			name: "blank_string_returns_empty",
			body: map[string]any{"keys": "   "},
			want: []string{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractKeys(tc.body)
			if len(got) == 0 && len(tc.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("extractKeys(%v) = %#v, want %#v", tc.body, got, tc.want)
			}
		})
	}
}
