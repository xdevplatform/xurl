package utils

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/fatih/color"
)

func TestFormatAndPrintResponsePreservesStrings(t *testing.T) {
	input := map[string][]string{
		"messages":                    {"Note:  keep both spaces", "12: 30", "https://example.com"},
		"quoted \"key\": with spaces": {"a: b"},
	}
	var out bytes.Buffer
	output, noColor := color.Output, color.NoColor
	defer func() { color.Output, color.NoColor = output, noColor }()
	color.Output, color.NoColor = &out, true
	if err := FormatAndPrintResponse(input); err != nil {
		t.Fatal(err)
	}
	var got map[string][]string
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, input) {
		t.Fatalf("got %#v, want %#v", got, input)
	}
}
