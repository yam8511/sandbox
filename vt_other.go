//go:build !windows

package main

// enableVTOutput：非 Windows 的 terminal 本來就懂 ANSI escape。
func enableVTOutput() error { return nil }
