//go:build !linux

package daemon

import (
	"errors"
	"os"
)

func checkQASink(_ *os.File, _ int) error {
	return errors.New("QA capture requires Linux POSIX ACL verification")
}
