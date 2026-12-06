//go:build !aix && !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris && !windows

package telegram

import "os"

// lockSessionFile 在不支持文件锁的平台（如 plan9/wasm）上退化为无锁。
// 这些平台不是 tgmcp 的发布目标；编译仍需通过。
func lockSessionFile(_ *os.File) error { return nil }

func unlockSessionFile(_ *os.File) {}
