package vela

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestVelaDV81DeclarationSurvivesRegistryPrefill(t *testing.T) {
	profiles := []string{"5", "7", "8.1", "8.4"}
	// The host fills the Apple/iOS registry policy ([5, 8]) before Vela's own
	// parser runs. The explicit 8.1 declaration must still be recorded for
	// server-side profile 7 conversion.
	cc := frontend.ClientCaps{DolbyVision: true, DVProfiles: []int{5, 8}}
	velaDolbyVisionProfiles(&cc, client{HDR: []string{"hdr10", "hlg", "dv"}, DolbyVisionProfiles: &profiles})
	if !cc.DV81Declared {
		t.Fatal("declared 8.1 was lost behind the registry profiles")
	}
	if !cc.DV84Declared {
		t.Fatal("declared 8.4 was lost behind the registry profiles")
	}
	if len(cc.DVProfiles) != 2 || cc.DVProfiles[0] != 5 || cc.DVProfiles[1] != 8 {
		t.Fatalf("registry profiles changed: %v", cc.DVProfiles)
	}

	// No client list, an empty list, or a list without 8.1 must not claim 8.1.
	for _, tc := range []struct {
		name     string
		profiles *[]string
	}{
		{"absent", nil},
		{"empty", &[]string{}},
		{"no 8.1", &[]string{"5", "7", "8.4"}},
	} {
		c := frontend.ClientCaps{DolbyVision: true, DVProfiles: []int{5, 8}}
		velaDolbyVisionProfiles(&c, client{HDR: []string{"hdr10", "dv"}, DolbyVisionProfiles: tc.profiles})
		if c.DV81Declared {
			t.Errorf("%s: DV81Declared=true", tc.name)
		}
		if tc.name == "no 8.1" && !c.DV84Declared {
			t.Errorf("no 8.1: DV84Declared=false despite declared 8.4")
		}
		if tc.name != "no 8.1" && c.DV84Declared {
			t.Errorf("%s: DV84Declared=true", tc.name)
		}
	}
}
