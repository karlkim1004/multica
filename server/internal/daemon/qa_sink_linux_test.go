package daemon

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestQASinkBoundary(t *testing.T) {
	path := t.TempDir()
	dir, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err := dir.Chmod(0700); err != nil {
		t.Fatal(err)
	}
	if err := checkQASink(dir, os.Geteuid()); err != nil {
		t.Fatal(err)
	}
	t.Logf("fixture=%s euid=%d mode=0700 access/default ACL absent", path, os.Geteuid())
	if checkQASink(dir, os.Geteuid()+1) == nil {
		t.Fatal("wrong owner accepted")
	}
	sink := QAFileTurnSink(path)
	key := QATurnKey{qaTaskID, 1}
	reject := func(reason string) {
		t.Helper()
		if err := sink.Validate(); err == nil {
			t.Fatal("preflight accepted " + reason)
		}
		if _, err := sink.Commit(t.Context(), key, "fixture"); err == nil {
			t.Fatal("accepted " + reason)
		} else {
			t.Log(reason, err)
		}
	}
	if err := dir.Chmod(0750); err != nil {
		t.Fatal(err)
	}
	reject("0750")
	if err := dir.Chmod(0700); err != nil {
		t.Fatal(err)
	}
	// Linux POSIX ACL version 2, owner, named user, group, mask, other.
	acl := binary.LittleEndian.AppendUint32(nil, 2)
	for _, entry := range [][3]uint32{{1, 7, 0xffffffff}, {2, 4, uint32(os.Geteuid())}, {4, 0, 0xffffffff}, {16, 0, 0xffffffff}, {32, 0, 0xffffffff}} {
		acl = binary.LittleEndian.AppendUint16(acl, uint16(entry[0]))
		acl = binary.LittleEndian.AppendUint16(acl, uint16(entry[1]))
		acl = binary.LittleEndian.AppendUint32(acl, entry[2])
	}
	for _, attr := range []string{"system.posix_acl_access", "system.posix_acl_default"} {
		if err := unix.Setxattr(path, attr, acl, 0); err != nil {
			t.Fatal(err)
		}
		reject(attr)
		if err := unix.Removexattr(path, attr); err != nil {
			t.Fatal(err)
		}
	}
	if entries, err := os.ReadDir(path); err != nil || len(entries) != 0 {
		t.Fatal("unexpected write", err)
	}
	if _, err := sink.Commit(t.Context(), key, "fixture"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(path, qaTaskID+"-1.json"))
	if err != nil {
		t.Fatal(err)
	}
	result := fmt.Sprintf(`{"id":"%s","attempt":1,"status":"completed"}`, qaTaskID)
	for _, tc := range []struct {
		name, record string
		ok           bool
	}{
		{"caller-copy-no-submission", result, true},
		{"wrong-attempt", fmt.Sprintf(`{"id":"%s","attempt":2,"status":"completed"}`, qaTaskID), false},
		{"wrong-id", `{"id":"018de82d-3efb-7d49-a0f2-5eb023ae35b3","attempt":1,"status":"completed"}`, false},
		{"incomplete", fmt.Sprintf(`{"id":"%s","attempt":1,"status":"running"}`, qaTaskID), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, pair := range [][2]string{{result, tc.record}, {tc.record, result}} {
				err := VerifyQACompletion(bytes.NewReader(data), bytes.NewBufferString(pair[0]), bytes.NewBufferString(pair[1]))
				if (err == nil) != tc.ok {
					t.Fatal("unexpected comparison", err)
				}
			}
		})
	}
}
