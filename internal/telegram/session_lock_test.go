package telegram

import (
	"path/filepath"
	"testing"
)

func TestSessionLockExclusiveInProcess(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.json")

	l1, err := AcquireSessionLock(path)
	if err != nil {
		t.Fatalf("第一次加锁失败: %v", err)
	}
	// 同进程重复获取应引用计数成功，而不是死锁或报错。
	l2, err := AcquireSessionLock(path)
	if err != nil {
		t.Fatalf("同进程重复加锁失败: %v", err)
	}
	l1.Release()
	l2.Release()
}
