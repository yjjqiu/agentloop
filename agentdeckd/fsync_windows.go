//go:build windows

package main

// syncDir 在 Windows 上没有等价的目录 fsync；os.Rename 的原子性也不由 Go
// 保证。因此 atomicWriteFile 在 Windows 上只能做到“尽量不写半截文件”，
// 不能宣称断电安全。
func syncDir(string) error { return nil }
