package telegram

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// SessionLock 是 session 文件的进程级独占锁。
//
// 同一账号只能有一个 tgmcp 进程连接 Telegram；两个进程共用同一 auth key
// 会被服务端判定 AUTH_KEY_DUPLICATED 并踢下线。锁文件跟随 session.json，
// 进程退出时由操作系统自动释放。
type SessionLock struct {
	path string
	file *os.File
}

var sessionLockRegistry = struct {
	sync.Mutex
	locks map[string]*sessionLockEntry
}{locks: make(map[string]*sessionLockEntry)}

type sessionLockEntry struct {
	lock *SessionLock
	refs int
}

// AcquireSessionLock 获取 session 的独占锁。
// 锁文件是 session.json 同目录下的 session.lock，不碰 session.json 本体。
// 同一进程内可重复获取（引用计数），第二个进程会得到明确错误。
func AcquireSessionLock(sessionPath string) (*SessionLock, error) {
	abs, err := filepath.Abs(sessionPath)
	if err != nil {
		abs = sessionPath
	}
	lockPath := abs + ".lock"

	sessionLockRegistry.Lock()
	defer sessionLockRegistry.Unlock()
	if entry, ok := sessionLockRegistry.locks[abs]; ok {
		entry.refs++
		return entry.lock, nil
	}

	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return nil, fmt.Errorf("创建 session 目录: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("打开 session 锁文件 %s: %w", lockPath, err)
	}
	if err := lockSessionFile(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf(
			"session 已被另一个 tgmcp 进程占用（%s）：同一账号不能同时被两个进程连接，"+
				"否则 Telegram 会返回 AUTH_KEY_DUPLICATED 并踢下线。请先停止另一个进程再启动",
			abs)
	}

	lock := &SessionLock{path: abs, file: f}
	sessionLockRegistry.locks[abs] = &sessionLockEntry{lock: lock, refs: 1}
	return lock, nil
}

// Path 返回被锁的 session 路径。
func (l *SessionLock) Path() string { return l.path }

// Release 释放一次引用；引用归零时解锁并关闭文件。
func (l *SessionLock) Release() {
	if l == nil {
		return
	}
	sessionLockRegistry.Lock()
	defer sessionLockRegistry.Unlock()
	entry, ok := sessionLockRegistry.locks[l.path]
	if !ok {
		return
	}
	entry.refs--
	if entry.refs > 0 {
		return
	}
	unlockSessionFile(l.file)
	_ = l.file.Close()
	delete(sessionLockRegistry.locks, l.path)
}
