//go:build linux || darwin

package api

import "golang.org/x/sys/unix"

func diskSpace(dir string) (uint64, uint64) {
	var info unix.Statfs_t
	if unix.Statfs(dir, &info) != nil {
		return 0, 0
	}
	return uint64(info.Bavail) * uint64(info.Bsize), uint64(info.Blocks) * uint64(info.Bsize)
}
