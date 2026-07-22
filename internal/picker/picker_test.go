package picker

import (
	"bytes"
	"strings"
	"testing"
)

func TestSearchReturnsExactMatch(t *testing.T) {
	var output bytes.Buffer
	selected, err := Search(strings.NewReader("pico\n"), &output, "TinyGo target", []Choice{
		{Value: "pico"},
		{Value: "pico-w"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if selected != "pico" {
		t.Fatalf("selected %q, want pico", selected)
	}
}

func TestSearchFiltersAndSelectsByNumber(t *testing.T) {
	var output bytes.Buffer
	selected, err := Search(strings.NewReader("arduino\n2\n"), &output, "TinyGo target", []Choice{
		{Value: "arduino-nano"},
		{Value: "arduino-uno"},
		{Value: "pico"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if selected != "arduino-uno" {
		t.Fatalf("selected %q, want arduino-uno", selected)
	}
}

func TestSearchRejectsClosedInput(t *testing.T) {
	_, err := Search(strings.NewReader(""), &bytes.Buffer{}, "TinyGo target", []Choice{{Value: "pico"}})
	if err == nil || !strings.Contains(err.Error(), "input closed") {
		t.Fatalf("expected closed-input error, got %v", err)
	}
}
