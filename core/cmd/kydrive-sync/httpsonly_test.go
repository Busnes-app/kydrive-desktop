//go:build httpsonly

package main

import (
	"os"
	"strings"
	"testing"
)

// The packaged build has no plain-http path, not even to this machine.
func TestPackagedCoreIsHTTPSOnly(t *testing.T) {
	for _, in := range []string{"http://localhost", "http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080", "http://drive.example.com"} {
		for _, self := range []bool{false, true} {
			if got, err := (LinkArgs{Server: in, SelfHosted: self}).origin(); err == nil || !strings.Contains(err.Error(), "https") {
				t.Errorf("%s: %q, %v", in, got, err)
			}
		}
	}
	if got, err := serverOrigin("https://localhost:8443"); err != nil || got != "https://localhost:8443" {
		t.Errorf("%q, %v", got, err)
	}
	for file, build := range map[string]string{
		"../../../linux/packaging/flatpak/com.kysecurity.drive.yml": "go build -tags=httpsonly ",
		"../../../scripts/flatpak.sh":                               "go build -tags=krotri,httpsonly ",
	} {
		if text, err := os.ReadFile(file); err != nil || !strings.Contains(string(text), build) {
			t.Errorf("%s does not build the core with this tag: %v", file, err)
		}
	}
}
