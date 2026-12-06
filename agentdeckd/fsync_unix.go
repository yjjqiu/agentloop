//go:build !windows

package main

import "os"

// syncDir 把目录项本身刷到磁盘，保证 rename 之后断电不会退回旧目录项。
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
