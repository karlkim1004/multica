package execenv

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCloneCodexSkillFileOnAPFS(t *testing.T) {
	dir := t.TempDir()
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		t.Fatal(err)
	}
	if fstype := unix.ByteSliceToString(fs.Fstypename[:]); fstype != "apfs" {
		t.Skipf("temporary directory uses %s", fstype)
	}

	src := filepath.Join(dir, "source.md")
	dst := filepath.Join(dir, "cloned.md")
	copied := filepath.Join(dir, "copied.md")
	const contents = "shared skill"
	if err := os.WriteFile(src, []byte(contents), 0o700); err != nil {
		t.Fatal(err)
	}
	if !tryCloneCodexSkillFile(src, dst) {
		t.Fatal("APFS clone failed")
	}
	if err := copyFile(src, copied); err != nil {
		t.Fatal(err)
	}
	clonedInfo, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	copiedInfo, err := os.Stat(copied)
	if err != nil {
		t.Fatal(err)
	}
	if clonedInfo.Mode() != copiedInfo.Mode() {
		t.Fatalf("clone mode %v differs from copy mode %v", clonedInfo.Mode(), copiedInfo.Mode())
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != contents {
		t.Fatalf("cloned skill = %q, err=%v", data, err)
	}
	if err := os.WriteFile(dst, []byte("task edit"), 0o644); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(src); err != nil || string(data) != contents {
		t.Fatalf("shared skill after clone write = %q, err=%v", data, err)
	}
}
