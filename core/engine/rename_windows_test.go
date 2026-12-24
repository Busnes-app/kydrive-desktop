package engine

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// A file goes from the open folder it was seen in to the other open one, also when another folder
// takes the place of either right before the move.
func TestMoveThroughOpenFoldersOnWindows(t *testing.T) {
	for _, swap := range []string{"", "from", "to"} {
		t.Run("swapped="+swap, func(t *testing.T) {
			at := t.TempDir()
			for _, d := range []string{"from", "to"} {
				mkdir(t, filepath.Join(at, d))
			}
			write := func(rel, data string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(at, rel), []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write("from/f.txt", "synced")
			top, err := os.OpenRoot(at)
			if err != nil {
				t.Fatal(err)
			}
			defer top.Close()
			from, err := top.OpenRoot("from")
			if err != nil {
				t.Fatal(err)
			}
			defer from.Close()
			to, err := top.OpenRoot("to")
			if err != nil {
				t.Fatal(err)
			}
			defer to.Close()
			swapped := false
			if swap != "" {
				testBeforeMove = func() {
					// Windows may refuse this while the folder, or a file in it, is open. Then it can't happen.
					if err := os.Rename(filepath.Join(at, swap), filepath.Join(at, "away")); err != nil {
						t.Logf("not swapped: %v", err)
						return
					}
					swapped = true
					mkdir(t, filepath.Join(at, swap))
					write(swap+"/f.txt", "another")
				}
				defer func() { testBeforeMove = nil }()
			}
			if err := renameNewTo(from, "f.txt", to, "g.txt"); err != nil {
				t.Fatal(err)
			}
			want := "to"
			if swapped && swap == "to" {
				want = "away"
			}
			if b, err := os.ReadFile(filepath.Join(at, want, "g.txt")); err != nil || string(b) != "synced" {
				t.Fatalf("%q %v", b, err)
			}
			if swapped {
				if b, err := os.ReadFile(filepath.Join(at, swap, "f.txt")); err != nil || string(b) != "another" {
					t.Fatalf("the other folder was touched: %q %v", b, err)
				}
			}
		})
	}
}

// It never replaces, and a file open elsewhere that may not be moved stays.
func TestMoveThroughOpenFoldersRefuses(t *testing.T) {
	at := t.TempDir()
	for name, data := range map[string]string{"f.txt": "f", "g.txt": "g"} {
		if err := os.WriteFile(filepath.Join(at, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir, err := os.OpenRoot(at)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	stays := func(when string, err error, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("%s: %v, want %v", when, err, want)
		}
		if b, err := os.ReadFile(filepath.Join(at, "f.txt")); err != nil || string(b) != "f" {
			t.Fatalf("%s: %q %v", when, b, err)
		}
	}
	stays("taken", renameNewTo(dir, "f.txt", dir, "g.txt"), fs.ErrExist)
	stays("not there", renameNewTo(dir, "none", dir, "h.txt"), fs.ErrNotExist)
	stays("not a name", renameNewTo(dir, "f.txt", dir, `..\h.txt`), fs.ErrInvalid)
	p, err := windows.UTF16PtrFromString(filepath.Join(at, "f.txt"))
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	stays("open elsewhere", renameNewTo(dir, "f.txt", dir, "h.txt"), windows.ERROR_SHARING_VIOLATION)
	windows.CloseHandle(h)
	if err := renameNewTo(dir, "f.txt", dir, "h.txt"); err != nil {
		t.Fatal(err)
	}
}
