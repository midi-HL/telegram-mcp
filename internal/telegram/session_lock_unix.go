//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package telegram

import (
	"os"
	"syscall"
)

// lockSessionFile 对 session 锁文件加非阻塞独占锁。
// 第二个进程会立刻失败，避免两个 tgmcp 共用同一 auth key 触发 AUTH_KEY_DUPLICATED。
func lockSessionFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// unlockSessionFile 释放锁（进程退出时系统也会自动释放）。
func unlockSessionFile(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
