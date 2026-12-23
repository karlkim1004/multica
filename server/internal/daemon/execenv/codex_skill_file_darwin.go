package execenv

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func cloneOrCopyCodexSkillFile(src, dst string) error {
	if tryCloneCodexSkillFile(src, dst) {
		return nil
	}
	return copyFile(src, dst)
}

// Clone regular file data on the destination volume without sharing writable
// inodes with other tasks. Stage privately because clonefile inherits source
// metadata before we can apply the same permissions as copyFile.
func tryCloneCodexSkillFile(src, dst string) bool {
	fd, err := unix.Open(src, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer unix.Close(fd)

	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Flags != 0 {
		return false
	}
	// The existing byte copy discards source extended attributes.
	if size, err := unix.Flistxattr(fd, nil); err != nil || size != 0 {
		return false
	}

	stage, err := os.MkdirTemp(filepath.Dir(dst), ".skill-clone-")
	if err != nil {
		return false
	}
	defer os.RemoveAll(stage)

	// Derive the usual 0644 file mode through creation so the process umask
	// also applies when we normalize the cloned file.
	modeFile, err := os.OpenFile(filepath.Join(stage, "mode"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return false
	}
	mode, err := modeFile.Stat()
	closeErr := modeFile.Close()
	if err != nil || closeErr != nil {
		return false
	}

	cloned := filepath.Join(stage, "data")
	if err := unix.Fclonefileat(fd, unix.AT_FDCWD, cloned, unix.CLONE_NOOWNERCOPY); err != nil {
		return false
	}
	if err := os.Chmod(cloned, mode.Mode().Perm()); err != nil {
		return false
	}
	// Publish exclusively, matching copyFile's behavior if dst already exists.
	return os.Link(cloned, dst) == nil
}
