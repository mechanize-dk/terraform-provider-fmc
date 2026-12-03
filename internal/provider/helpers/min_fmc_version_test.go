package helpers

import (
	"testing"

	"github.com/hashicorp/go-version"
)

func TestCheckMinFMCVersion(t *testing.T) {
	cases := []struct {
		raw     string
		wantErr bool
	}{
		{"7.6.1", true},
		{"10.1.0", true},
		{"10.1.1", false},
		{"10.1.1.1", false},
		{"11.0.0", false},
	}
	for _, c := range cases {
		err := CheckMinFMCVersion(version.Must(version.NewVersion(c.raw)), c.raw)
		if (err != nil) != c.wantErr {
			t.Errorf("version %s: wantErr=%v, got %v", c.raw, c.wantErr, err)
		}
	}
	if err := CheckMinFMCVersion(nil, "garbage"); err == nil {
		t.Error("nil version: expected an error")
	}
}
