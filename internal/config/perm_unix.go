//go:build unix

package config

import (
	"fmt"
	"os"
	"syscall"
)

func checkOwnership(path string, info os.FileInfo) error {
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%s 权限为 %04o，请执行 chmod 600", path, perm)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid != 0 && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s 必须归 root 或当前用户所有", path)
	}
	return nil
}
