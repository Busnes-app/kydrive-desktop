package engine

import (
	"path/filepath"
	"testing"
)

// After a power cut the state database may remember more than the folder does: SQLite syncs its
// own file, not the folder a download was renamed into. A file recorded as synced and missing
// on disk reads as deleted here, and the next pass would delete it on the server. So the folder
// is synced once the file is in place and before the record is written.
func TestFolderIsSyncedBeforeTheRecord(t *testing.T) {
	v := setup(t, nil)
	v.r.Put(t, v.ws, "Plans/a.txt", []byte("hello"))
	in := map[string]string{v.path(""): "Plans", v.path("Plans"): "Plans/a.txt"}
	old := syncDir
	t.Cleanup(func() { syncDir = old })
	syncDir = func(dir string) {
		rel := in[dir]
		if it, err := v.e.DB.ItemAt(v.ws, rel); err != nil || it != nil {
			t.Errorf("%s was recorded before its folder was synced (%v)", rel, err)
		}
		if missing(filepath.Join(v.path(""), rel)) {
			t.Errorf("%s was not in place when its folder was synced", rel)
		}
		delete(in, dir)
	}
	v.sync()
	if v.read("Plans/a.txt") != "hello" || len(in) > 0 {
		t.Errorf("never synced: %v", in)
	}
}
