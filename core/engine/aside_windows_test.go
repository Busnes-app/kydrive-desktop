package engine

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A file open elsewhere without delete sharing does not move, and the try leaves nothing at the
// destination; a file already there is never replaced.
func TestRenameNewOfAnOpenFile(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	if err := os.WriteFile(src, []byte("src"), 0o644); err != nil {
		t.Fatal(err)
	}
	name, err := syscall.UTF16PtrFromString(src)
	if err != nil {
		t.Fatal(err)
	}
	h, err := syscall.CreateFile(name, syscall.GENERIC_READ, syscall.FILE_SHARE_READ, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := renameNew(src, dst); err == nil || errors.Is(err, fs.ErrExist) {
			t.Fatalf("renameNew of an open file: %v", err)
		}
		if !missing(dst) || missing(src) {
			t.Fatal("a failed move left a copy, or lost the file")
		}
	}
	syscall.CloseHandle(h)
	if err := renameNew(src, dst); err != nil || !missing(src) || missing(dst) {
		t.Fatalf("once closed: %v", err)
	}
}
