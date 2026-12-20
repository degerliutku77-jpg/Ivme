//go:build !linux && !darwin && !windows

package hw

import "syscall"

func statfsName(*syscall.Statfs_t) string { return "" }

func fsName(string) string { return "" }
