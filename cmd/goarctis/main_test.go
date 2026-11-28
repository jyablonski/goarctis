package main

import (
	"slices"
	"testing"
)

func TestParseDisableList(t *testing.T) {
	yes, no := true, false
	legacy := map[string]*bool{"hyperx": &yes, "razer": &no}

	got, err := parseDisableList(" Razer, system,,razer ", legacy)
	if err != nil {
		t.Fatalf("parseDisableList: %v", err)
	}
	if want := []string{"razer", "system", "hyperx"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	if _, err := parseDisableList("razer,toaster", nil); err == nil {
		t.Fatal("expected an error for an unknown source")
	}
}

func TestDisableNamesCoverEveryKind(t *testing.T) {
	names := disableNames()
	for _, want := range []string{"gamebuds", "hyperx", "hammerhead", "razer", "system"} {
		if !slices.Contains(names, want) {
			t.Fatalf("disableNames() = %v, missing %q", names, want)
		}
	}
}
