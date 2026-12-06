package main

// 原子写文件：同目录唯一临时文件 + fsync + rename，避免写到一半的配置 / 状态被读到。

import (
	"fmt"
	"os"
	"path/filepath"
)

// atomicWriteFile 把 data 原子地写到 path。
// 临时文件必须落在目标目录里，rename 才是同一文件系统内的原子替换。
//
// 平台差异必须如实标注：Unix 上文件 fsync + rename + 目录 fsync 才具备
// “崩溃后要么是旧内容、要么是新内容”的持久性保证；Windows 的 os.Rename 依靠
// MoveFileEx(REPLACE_EXISTING) 覆盖，Go 文档并不保证原子性，syncDir 也是空操作，
// 因此这里不能宣称 Windows 上具备断电安全。
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("替换 %s 失败: %w", filepath.Base(path), err)
	}
	cleanup = false
	// rename 本身也要落盘，否则断电后目录项可能仍指向旧文件。
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("同步目录失败: %w", err)
	}
	return nil
}
