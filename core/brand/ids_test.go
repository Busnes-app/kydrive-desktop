package brand

import (
	"encoding/json"
	"os"
	"runtime"
	"testing"
)

// Installed copies keep their folder and keyring entries, and the Linux shell, which reads
// apps.json, finds its own core and not the other app's.
func TestEachAppKeepsItsOwnPlaces(t *testing.T) {
	var apps map[string]struct{ ID, State, Folder, App, Core string }
	if b, err := os.ReadFile("../../linux/packaging/apps.json"); err != nil || json.Unmarshal(b, &apps) != nil {
		t.Fatal(err)
	}
	ky, krotri := apps["ky"], apps["krotri"]
	if ky.ID != "com.kysecurity.drive" || ky.State != "kydrive" || ky.Folder != "KyDrive" || ky.App != "kydrive-desktop" || ky.Core != "kydrive-sync" {
		t.Errorf("KyDrive moved: %+v", ky)
	}
	if krotri.ID != "com.krotri.drive" || krotri.State != "krotri-drive" || krotri.Folder != "Krotri Drive" || krotri.App != "krotri-drive" || krotri.Core != "krotri-drive-sync" {
		t.Errorf("Krotri Drive moved: %+v", krotri)
	}
	if ky.ID == krotri.ID || ky.State == krotri.State || ky.Folder == krotri.Folder || ky.App == krotri.App || ky.Core == krotri.Core {
		t.Errorf("the apps share something: %+v %+v", ky, krotri)
	}
	want, keyring := ky, "KyDrive"
	if runtime.GOOS == "linux" && Name == "Krotri Drive" {
		want, keyring = krotri, "Krotri Drive"
	}
	if State != want.State || Folder != want.Folder || Keyring != keyring || Core != want.Core {
		t.Errorf("%s uses %q, %q, %q and %q", Name, State, Folder, Keyring, Core)
	}
}
