package workspace

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

func TestLocalDiskMounts(t *testing.T) {
	const output = `Filesystem 512-blocks Used Available Capacity Mounted on
/dev/disk3s1 100 2 98 2% /
/dev/disk3s5 100 90 10 90% /System/Volumes/Data
devfs 100 2 98 2% /dev
/dev/disk4s1 200 1 199 1% /Volumes/An  External Disk
remote:/share 200 1 199 1% /Volumes/Remote
/dev/disk3s5 100 90 10 90% /System/Volumes/Data
`
	want := []string{"/", "/System/Volumes/Data", "/Volumes/An  External Disk"}
	if got := localDiskMounts(output, "darwin"); !reflect.DeepEqual(got, want) {
		t.Fatalf("mounts=%q want %q", got, want)
	}
	if got := localDiskMounts("overlay 10 5 5 50% /\ntmpfs 10 5 5 50% /run", "linux"); !reflect.DeepEqual(got, []string{"/"}) {
		t.Fatalf("Linux root mounts=%q", got)
	}
}

func TestLargestRegularFileMetadata(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("local disk search supports macOS and Linux")
	}
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	large := filepath.Join(root, "large file\nwith newline")
	for path, size := range map[string]int64{large: 20, filepath.Join(root, "small"): 3, outside: 100} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, size); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "symlink")); err != nil {
		t.Fatal(err)
	}
	got, err := searchLargestFile(t.Context(), []string{root}, 0)
	if err != nil || got.Path != large || got.Bytes != 20 || got.ErrorMessages != 0 {
		t.Fatalf("largest=%+v err=%v", got, err)
	}
}
