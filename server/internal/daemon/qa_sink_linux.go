package daemon

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// Check the descriptor used for the write, including inheritable ACLs.
func checkQASink(dir *os.File, uid int) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &st); err != nil {
		return err
	}
	if st.Uid != uint32(uid) || st.Mode&07777 != 0700 {
		return errors.New("QA sink must be owned by the effective user with mode 0700")
	}
	for _, name := range []string{"system.posix_acl_access", "system.posix_acl_default"} {
		_, err := unix.Fgetxattr(int(dir.Fd()), name, nil)
		if !errors.Is(err, unix.ENODATA) {
			return errors.New("QA sink ACL present or unverifiable: " + name)
		}
	}
	return nil
}
